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
	"fmt"
	"net/http"
	"testing"

	"github.com/gophercloud/gophercloud"
	osports "github.com/gophercloud/gophercloud/openstack/networking/v2/ports"
	th "github.com/gophercloud/gophercloud/testhelper"
	"github.com/gophercloud/gophercloud/testhelper/client"
	"go.uber.org/zap"

	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	openstacktypes "k8c.io/machine-controller/sdk/cloudprovider/openstack"
)

const (
	testNetworkID = "d32019d3-bc6e-4319-9c1d-6722fc136a22"
	testPortID    = "65c0ee9f-d634-4522-8954-51021b570b0d"
	testSGID      = "85cc3048-abc3-43cc-89b3-377341426ac5"
	testUID       = "6f7d3c1e-0000-4000-8000-000000000001"
)

var testNTPOpts = []openstacktypes.ExtraDHCPOption{{Name: "ntp-server", Value: "192.0.2.10"}}

func testNetClient() *gophercloud.ServiceClient {
	c := client.ServiceClient()
	c.ResourceBase = th.Endpoint() + "v2.0/"
	return c
}

func testMachine() *clusterv1alpha1.Machine {
	m := &clusterv1alpha1.Machine{}
	m.UID = testUID
	m.Spec.Name = "test"
	return m
}

func portJSON(deviceID string) string {
	return fmt.Sprintf(`{
		"id": %q, "network_id": %q, "name": "test",
		"description": "machine-controller managed port, machine-uid=%s",
		"device_id": %q, "status": "DOWN"
	}`, testPortID, testNetworkID, testUID, deviceID)
}

// handleListManagedPorts serves GET /v2.0/ports. It checks that the managed
// port lookup filters by name and description.
func handleListManagedPorts(t *testing.T, mux *http.ServeMux, portsJSON string, post http.HandlerFunc) {
	mux.HandleFunc("/v2.0/ports", func(w http.ResponseWriter, r *http.Request) {
		th.TestHeader(t, r, "X-Auth-Token", client.TokenID)
		switch r.Method {
		case http.MethodGet:
			th.TestFormValues(t, r, map[string]string{
				"name":        "test",
				"description": "machine-controller managed port, machine-uid=" + testUID,
			})
			w.Header().Add("Content-Type", "application/json")
			fmt.Fprintf(w, `{"ports": [%s]}`, portsJSON)
		case http.MethodPost:
			if post == nil {
				t.Errorf("unexpected port creation")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			post(w, r)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})
}

func TestValidateExtraDHCPOptions(t *testing.T) {
	tests := []struct {
		name    string
		opts    []openstacktypes.ExtraDHCPOption
		wantErr bool
	}{
		{name: "valid", opts: testNTPOpts},
		{name: "valid v4 and v6 with same name", opts: []openstacktypes.ExtraDHCPOption{
			{Name: "ntp-server", Value: "192.0.2.10", IPVersion: 4},
			{Name: "ntp-server", Value: "2001:db8::10", IPVersion: 6},
		}},
		{name: "empty name", opts: []openstacktypes.ExtraDHCPOption{{Value: "x"}}, wantErr: true},
		{name: "empty value", opts: []openstacktypes.ExtraDHCPOption{{Name: "ntp-server"}}, wantErr: true},
		{name: "bad ip version", opts: []openstacktypes.ExtraDHCPOption{{Name: "a", Value: "b", IPVersion: 5}}, wantErr: true},
		{name: "duplicate (implicit v4)", opts: []openstacktypes.ExtraDHCPOption{
			{Name: "ntp-server", Value: "192.0.2.10"},
			{Name: "ntp-server", Value: "192.0.2.11", IPVersion: 4},
		}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateExtraDHCPOptions(tt.opts); (err != nil) != tt.wantErr {
				t.Errorf("validateExtraDHCPOptions() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestEnsureManagedPortCreatesPortWithDHCPOptions(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	handleListManagedPorts(t, th.Mux, "", func(w http.ResponseWriter, r *http.Request) {
		th.TestJSONRequest(t, r, fmt.Sprintf(`{
			"port": {
				"network_id": %q,
				"name": "test",
				"description": "machine-controller managed port, machine-uid=%s",
				"security_groups": [%q],
				"extra_dhcp_opts": [{"opt_name": "ntp-server", "opt_value": "192.0.2.10"}]
			}
		}`, testNetworkID, testUID, testSGID))
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"port": %s}`, portJSON(""))
	})

	port, err := ensureManagedPort(zap.NewNop().Sugar(), testNetClient(), testMachine(), testNetworkID, []string{testSGID}, false, testNTPOpts)
	if err != nil {
		t.Fatalf("ensureManagedPort() error = %v", err)
	}
	if port.ID != testPortID {
		t.Errorf("got port %q, want %q", port.ID, testPortID)
	}
}

func TestEnsureManagedPortDisablePortSecurity(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	handleListManagedPorts(t, th.Mux, "", func(w http.ResponseWriter, r *http.Request) {
		th.TestJSONRequest(t, r, fmt.Sprintf(`{
			"port": {
				"network_id": %q,
				"name": "test",
				"description": "machine-controller managed port, machine-uid=%s",
				"security_groups": [],
				"port_security_enabled": false,
				"extra_dhcp_opts": [{"opt_name": "ntp-server", "opt_value": "192.0.2.10"}]
			}
		}`, testNetworkID, testUID))
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"port": %s}`, portJSON(""))
	})

	if _, err := ensureManagedPort(zap.NewNop().Sugar(), testNetClient(), testMachine(), testNetworkID, nil, true, testNTPOpts); err != nil {
		t.Fatalf("ensureManagedPort() error = %v", err)
	}
}

func TestEnsureManagedPortReusesUnattachedPort(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	// No POST handler: creating a port would fail the test.
	handleListManagedPorts(t, th.Mux, portJSON(""), nil)

	port, err := ensureManagedPort(zap.NewNop().Sugar(), testNetClient(), testMachine(), testNetworkID, []string{testSGID}, false, testNTPOpts)
	if err != nil {
		t.Fatalf("ensureManagedPort() error = %v", err)
	}
	if port.ID != testPortID {
		t.Errorf("got port %q, want reused port %q", port.ID, testPortID)
	}
}

func TestEnsureManagedPortSkipsAttachedPort(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	created := false
	handleListManagedPorts(t, th.Mux, portJSON("some-other-server"), func(w http.ResponseWriter, _ *http.Request) {
		created = true
		w.Header().Add("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"port": %s}`, portJSON(""))
	})

	if _, err := ensureManagedPort(zap.NewNop().Sugar(), testNetClient(), testMachine(), testNetworkID, nil, false, testNTPOpts); err != nil {
		t.Fatalf("ensureManagedPort() error = %v", err)
	}
	if !created {
		t.Errorf("expected a new port to be created when the existing one is attached")
	}
}

func TestDeleteManagedPortLogged(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	deleted := false
	th.Mux.HandleFunc("/v2.0/ports/"+testPortID, func(w http.ResponseWriter, r *http.Request) {
		th.TestMethod(t, r, http.MethodDelete)
		deleted = true
		w.WriteHeader(http.StatusNoContent)
	})

	deleteManagedPortLogged(zap.NewNop().Sugar(), testNetClient(), &osports.Port{ID: testPortID})
	deleteManagedPortLogged(zap.NewNop().Sugar(), testNetClient(), nil) // must be a no-op
	if !deleted {
		t.Errorf("expected port to be deleted")
	}
}

func TestMigrateManagedPortsUID(t *testing.T) {
	th.SetupHTTP()
	defer th.TeardownHTTP()

	handleListManagedPorts(t, th.Mux, portJSON(""), nil)
	th.Mux.HandleFunc("/v2.0/ports/"+testPortID, func(w http.ResponseWriter, r *http.Request) {
		th.TestMethod(t, r, http.MethodPut)
		th.TestJSONRequest(t, r, `{"port": {"description": "machine-controller managed port, machine-uid=new-uid"}}`)
		w.Header().Add("Content-Type", "application/json")
		fmt.Fprintf(w, `{"port": %s}`, portJSON(""))
	})

	if err := migrateManagedPortsUID(testNetClient(), "test", testUID, "new-uid"); err != nil {
		t.Fatalf("migrateManagedPortsUID() error = %v", err)
	}
}

func TestCheckExtraDHCPOptExtension(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "available", status: http.StatusOK},
		{name: "missing", status: http.StatusNotFound, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			th.SetupHTTP()
			defer th.TeardownHTTP()
			th.Mux.HandleFunc("/v2.0/extensions/extra_dhcp_opt", func(w http.ResponseWriter, r *http.Request) {
				th.TestMethod(t, r, http.MethodGet)
				w.Header().Add("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				if tt.status == http.StatusOK {
					fmt.Fprint(w, `{"extension": {"alias": "extra_dhcp_opt", "name": "Neutron Extra DHCP options"}}`)
				}
			})
			if err := checkExtraDHCPOptExtension(testNetClient()); (err != nil) != tt.wantErr {
				t.Errorf("checkExtraDHCPOptExtension() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
