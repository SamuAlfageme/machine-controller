/*
Copyright 2019 The Machine Controller Authors.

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
	"k8c.io/machine-controller/sdk/jsonutil"
	"k8c.io/machine-controller/sdk/providerconfig"
)

type RawConfig struct {
	// Auth details
	IdentityEndpoint            providerconfig.ConfigVarString `json:"identityEndpoint,omitempty"`
	Username                    providerconfig.ConfigVarString `json:"username,omitempty"`
	Password                    providerconfig.ConfigVarString `json:"password,omitempty"`
	ApplicationCredentialID     providerconfig.ConfigVarString `json:"applicationCredentialID,omitempty"`
	ApplicationCredentialSecret providerconfig.ConfigVarString `json:"applicationCredentialSecret,omitempty"`
	DomainName                  providerconfig.ConfigVarString `json:"domainName,omitempty"`
	ProjectName                 providerconfig.ConfigVarString `json:"projectName,omitempty"`
	ProjectID                   providerconfig.ConfigVarString `json:"projectID,omitempty"`
	TenantName                  providerconfig.ConfigVarString `json:"tenantName,omitempty"`
	TenantID                    providerconfig.ConfigVarString `json:"tenantID,omitempty"`
	TokenID                     providerconfig.ConfigVarString `json:"tokenId,omitempty"`
	Region                      providerconfig.ConfigVarString `json:"region,omitempty"`
	InstanceReadyCheckPeriod    providerconfig.ConfigVarString `json:"instanceReadyCheckPeriod,omitempty"`
	InstanceReadyCheckTimeout   providerconfig.ConfigVarString `json:"instanceReadyCheckTimeout,omitempty"`
	ComputeAPIVersion           providerconfig.ConfigVarString `json:"computeAPIVersion,omitempty"`

	// Machine details
	Image                 providerconfig.ConfigVarString   `json:"image"`
	Flavor                providerconfig.ConfigVarString   `json:"flavor"`
	SecurityGroups        []providerconfig.ConfigVarString `json:"securityGroups,omitempty"`
	Network               providerconfig.ConfigVarString   `json:"network,omitempty"`
	Networks              []providerconfig.ConfigVarString `json:"networks,omitempty"`
	Subnet                providerconfig.ConfigVarString   `json:"subnet,omitempty"`
	FloatingIPPool        providerconfig.ConfigVarString   `json:"floatingIpPool,omitempty"`
	AvailabilityZone      providerconfig.ConfigVarString   `json:"availabilityZone,omitempty"`
	TrustDevicePath       providerconfig.ConfigVarBool     `json:"trustDevicePath"`
	RootDiskSizeGB        *int                             `json:"rootDiskSizeGB"`
	RootDiskVolumeType    providerconfig.ConfigVarString   `json:"rootDiskVolumeType,omitempty"`
	NodeVolumeAttachLimit *uint                            `json:"nodeVolumeAttachLimit"`
	ServerGroup           providerconfig.ConfigVarString   `json:"serverGroup"`
	ConfigDrive           providerconfig.ConfigVarBool     `json:"configDrive,omitempty"`
	DisablePortSecurity   providerconfig.ConfigVarBool     `json:"disablePortSecurity,omitempty"`
	// ExtraDHCPOptions are set on the Neutron port of the primary network.
	// When set, machine-controller pre-creates that port (instead of letting
	// Nova create it) so the options are already in place for the instance's
	// first DHCP request, and deletes it again when the machine is deleted.
	// Requires the Neutron "extra_dhcp_opt" API extension.
	ExtraDHCPOptions []ExtraDHCPOption `json:"extraDHCPOptions,omitempty"`
	// This tag is related to server metadata, not compute server's tag
	Tags map[string]string `json:"tags,omitempty"`
}

// ExtraDHCPOption is a single Neutron extra DHCP option, e.g.
// {name: "ntp-server", value: "192.0.2.10"}. Option names depend on the
// Neutron DHCP backend (dnsmasq uses "ntp-server", OVN uses "ntp_server").
type ExtraDHCPOption struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	// IPVersion is 4 or 6. Empty defaults to Neutron's default (4).
	IPVersion int `json:"ipVersion,omitempty"`
}

func GetConfig(pconfig providerconfig.Config) (*RawConfig, error) {
	rawConfig := &RawConfig{}

	return rawConfig, jsonutil.StrictUnmarshal(pconfig.CloudProviderSpec.Raw, rawConfig)
}
