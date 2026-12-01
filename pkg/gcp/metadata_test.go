package gcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMetadataClientLookupDynamicNIC(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader("missing header")),
			}, nil
		}
		var body string
		switch r.URL.Path {
		case "/instance/network-interfaces/":
			body = `[
				{
					"mac": "42:01:0a:80:00:02",
					"ip": "10.128.0.2",
					"gateway": "10.128.0.1",
					"subnetmask": "255.255.240.0",
					"mtu": 1460
				}
			]`
		case "/instance/vlan-network-interfaces/":
			body = `{
				"0": {
					"42": {
						"vlan": 42,
						"mac": "42:01:0a:c8:00:05",
						"ip": "10.200.0.5",
						"gateway": "10.200.0.1",
						"subnetmask": "255.255.240.0",
						"mtu": 1460,
						"ipAliases": ["10.200.0.32/27"]
					}
				}
			}`
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	client := &MetadataClient{
		BaseURL:    "http://metadata.test",
		HTTPClient: &http.Client{Transport: transport},
	}
	parent, vlan, err := client.LookupDynamicNIC(context.Background(), "nic0", 42)
	if err != nil {
		t.Fatalf("LookupDynamicNIC failed: %v", err)
	}
	if parent == nil || parent.MAC != "42:01:0a:80:00:02" {
		t.Fatalf("unexpected parent: %+v", parent)
	}
	if vlan == nil || vlan.MAC != "42:01:0a:c8:00:05" || vlan.Gateway != "10.200.0.1" || vlan.Subnetmask != "255.255.240.0" {
		t.Fatalf("unexpected vlan: %+v", vlan)
	}
	if len(vlan.IPAliases) != 1 || vlan.IPAliases[0] != "10.200.0.32/27" {
		t.Fatalf("unexpected ip aliases: %v", vlan.IPAliases)
	}
}
