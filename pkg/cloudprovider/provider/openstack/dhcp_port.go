/*
Copyright 2026 The Machine Controller Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package openstack

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud"
	goopenstack "github.com/gophercloud/gophercloud/openstack"
	osextensions "github.com/gophercloud/gophercloud/openstack/networking/v2/extensions"
	"github.com/gophercloud/gophercloud/openstack/networking/v2/extensions/extradhcpopts"
	"github.com/gophercloud/gophercloud/openstack/networking/v2/extensions/portsecurity"
	osports "github.com/gophercloud/gophercloud/openstack/networking/v2/ports"
	"go.uber.org/zap"

	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	openstacktypes "k8c.io/machine-controller/sdk/cloudprovider/openstack"

	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
)

const (
	// extraDHCPOptExtensionAlias is the Neutron API extension needed to set
	// extra DHCP options on ports.
	extraDHCPOptExtensionAlias = "extra_dhcp_opt"

	// managedPortDescriptionPrefix marks ports that machine-controller created
	// itself. The machine UID follows it, so a port can be found again on retry
	// (adopted) and on deletion (cleaned up) without needing the optional
	// Neutron tag extension.
	managedPortDescriptionPrefix = "machine-controller managed port, machine-uid="
)

func managedPortDescription(uid types.UID) string {
	return managedPortDescriptionPrefix + string(uid)
}

func validateExtraDHCPOptions(opts []openstacktypes.ExtraDHCPOption) error {
	seen := map[string]struct{}{}
	for i, o := range opts {
		if strings.TrimSpace(o.Name) == "" {
			return fmt.Errorf("extraDHCPOptions[%d]: name must not be empty", i)
		}
		if strings.TrimSpace(o.Value) == "" {
			return fmt.Errorf("extraDHCPOptions[%d] (%s): value must not be empty", i, o.Name)
		}
		if o.IPVersion != 0 && o.IPVersion != 4 && o.IPVersion != 6 {
			return fmt.Errorf("extraDHCPOptions[%d] (%s): ipVersion must be 4 or 6, got %d", i, o.Name, o.IPVersion)
		}
		ipVersion := o.IPVersion
		if ipVersion == 0 {
			ipVersion = 4
		}
		key := fmt.Sprintf("%s/%d", o.Name, ipVersion)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("extraDHCPOptions[%d]: option %q is set more than once for IPv%d", i, o.Name, ipVersion)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func checkExtraDHCPOptExtension(netClient *gophercloud.ServiceClient) error {
	if _, err := osextensions.Get(netClient, extraDHCPOptExtensionAlias).Extract(); err != nil {
		if errors.As(err, &gophercloud.ErrDefault404{}) {
			return fmt.Errorf("extraDHCPOptions is set, but the Neutron API extension %q is not available in this cloud", extraDHCPOptExtensionAlias)
		}
		return fmt.Errorf("failed to check for Neutron API extension %q: %w", extraDHCPOptExtensionAlias, err)
	}
	return nil
}

func toCreateExtraDHCPOpts(opts []openstacktypes.ExtraDHCPOption) []extradhcpopts.CreateExtraDHCPOpt {
	out := make([]extradhcpopts.CreateExtraDHCPOpt, 0, len(opts))
	for _, o := range opts {
		out = append(out, extradhcpopts.CreateExtraDHCPOpt{
			OptName:   o.Name,
			OptValue:  o.Value,
			IPVersion: gophercloud.IPVersion(o.IPVersion),
		})
	}
	return out
}

// resolveSecurityGroupIDs maps security group names to IDs. Nova accepts names
// at server creation, but it does not apply server-level security groups to
// ports that already exist, so they have to be set on the port directly.
func resolveSecurityGroupIDs(client *gophercloud.ProviderClient, region string, names []string) ([]string, error) {
	ids := make([]string, 0, len(names))
	for _, name := range names {
		if looksLikeID(name) {
			ids = append(ids, name)
			continue
		}
		sg, err := getSecurityGroup(client, region, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get security group %q: %w", name, err)
		}
		ids = append(ids, sg.ID)
	}
	return ids, nil
}

// findManagedPorts returns the ports machine-controller created for the machine.
func findManagedPorts(netClient *gophercloud.ServiceClient, machineName string, uid types.UID) ([]osports.Port, error) {
	description := managedPortDescription(uid)
	allPages, err := osports.List(netClient, osports.ListOpts{
		Name:        machineName,
		Description: description,
	}).AllPages()
	if err != nil {
		return nil, err
	}
	allPorts, err := osports.ExtractPorts(allPages)
	if err != nil {
		return nil, err
	}

	// Filter client-side too, in case the cloud ignores a query filter.
	var result []osports.Port
	for _, p := range allPorts {
		if p.Name == machineName && p.Description == description {
			result = append(result, p)
		}
	}
	return result, nil
}

// ensureManagedPort returns an unattached managed port on the network for this
// machine, creating it if needed. Reusing a leftover port makes Create
// idempotent when an earlier attempt created the port but failed before the
// server was created (or the server was deleted after a fatal error).
func ensureManagedPort(
	log *zap.SugaredLogger,
	netClient *gophercloud.ServiceClient,
	machine *clusterv1alpha1.Machine,
	networkID string,
	securityGroupIDs []string,
	disablePortSecurity bool,
	opts []openstacktypes.ExtraDHCPOption,
) (*osports.Port, error) {
	existing, err := findManagedPorts(netClient, machine.Spec.Name, machine.UID)
	if err != nil {
		return nil, fmt.Errorf("failed to list managed ports: %w", err)
	}
	for i, p := range existing {
		if p.NetworkID == networkID && p.DeviceID == "" {
			log.Infow("Reusing existing managed port", "port", p.ID)
			return &existing[i], nil
		}
	}

	baseOpts := osports.CreateOpts{
		NetworkID:   networkID,
		Name:        machine.Spec.Name,
		Description: managedPortDescription(machine.UID),
	}
	var portSecurityEnabled *bool
	if disablePortSecurity {
		empty := []string{}
		baseOpts.SecurityGroups = &empty
		disabled := false
		portSecurityEnabled = &disabled
	} else {
		baseOpts.SecurityGroups = &securityGroupIDs
	}

	createOpts := extradhcpopts.CreateOptsExt{
		CreateOptsBuilder: portsecurity.PortCreateOptsExt{
			CreateOptsBuilder:   baseOpts,
			PortSecurityEnabled: portSecurityEnabled,
		},
		ExtraDHCPOpts: toCreateExtraDHCPOpts(opts),
	}

	port, err := osports.Create(netClient, createOpts).Extract()
	if err != nil {
		return nil, err
	}
	log.Infow("Created managed port with extra DHCP options", "port", port.ID, "network", networkID)
	return port, nil
}

// deleteManagedPortLogged removes a port created in this Create call after the
// server could not be created. Errors are only logged: the port is found again
// and reused on the next attempt, or removed in Cleanup.
func deleteManagedPortLogged(log *zap.SugaredLogger, netClient *gophercloud.ServiceClient, port *osports.Port) {
	if port == nil {
		return
	}
	if err := osports.Delete(netClient, port.ID).ExtractErr(); err != nil && !errors.As(err, &gophercloud.ErrDefault404{}) {
		utilruntime.HandleError(fmt.Errorf("failed to delete managed port %s after server creation failed: %w", port.ID, err))
		return
	}
	log.Infow("Deleted managed port after server creation failed", "port", port.ID)
}

// cleanupManagedPorts deletes every port machine-controller created for the
// machine. Call it only once the instance is gone.
func (p *provider) cleanupManagedPorts(log *zap.SugaredLogger, machine *clusterv1alpha1.Machine) error {
	c, _, _, err := p.getConfig(machine.Spec.ProviderSpec)
	if err != nil {
		return err
	}
	if len(c.ExtraDHCPOptions) == 0 {
		return nil
	}

	client, err := p.clientGetter(c)
	if err != nil {
		return err
	}
	netClient, err := goopenstack.NewNetworkV2(client, gophercloud.EndpointOpts{Region: c.Region})
	if err != nil {
		return err
	}

	ports, err := findManagedPorts(netClient, machine.Spec.Name, machine.UID)
	if err != nil {
		return err
	}
	for _, port := range ports {
		if err := osports.Delete(netClient, port.ID).ExtractErr(); err != nil && !errors.As(err, &gophercloud.ErrDefault404{}) {
			return fmt.Errorf("failed to delete port %s: %w", port.ID, err)
		}
		log.Infow("Deleted managed port", "port", port.ID)
	}
	return nil
}

func migrateManagedPortsUID(netClient *gophercloud.ServiceClient, machineName string, oldUID, newUID types.UID) error {
	ports, err := findManagedPorts(netClient, machineName, oldUID)
	if err != nil {
		return err
	}
	description := managedPortDescription(newUID)
	for _, port := range ports {
		if _, err := osports.Update(netClient, port.ID, osports.UpdateOpts{Description: &description}).Extract(); err != nil {
			return fmt.Errorf("failed to update port %s: %w", port.ID, err)
		}
	}
	return nil
}
