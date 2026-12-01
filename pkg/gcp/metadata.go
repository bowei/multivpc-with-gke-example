package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultMetadataBaseURL = "http://metadata.google.internal/computeMetadata/v1"

// MetadataVLANInterface represents a Dynamic NIC entry from GCE Metadata Server's
// /instance/vlan-network-interfaces/?recursive=true endpoint.
type MetadataVLANInterface struct {
	VLAN            int64    `json:"vlan"`
	MAC             string   `json:"mac"`
	IP              string   `json:"ip"`
	Gateway         string   `json:"gateway"`
	Subnetmask      string   `json:"subnetmask"`
	MTU             int32    `json:"mtu"`
	IPAliases       []string `json:"ipAliases"`
	Network         string   `json:"network"`
	Subnetwork      string   `json:"subnetwork"`
	ParentInterface string   `json:"parentInterface"`
}

// MetadataNIC represents one parent vNIC entry from GCE Metadata Server's
// /instance/network-interfaces/?recursive=true endpoint.
type MetadataNIC struct {
	MAC        string   `json:"mac"`
	IP         string   `json:"ip"`
	Gateway    string   `json:"gateway"`
	Subnetmask string   `json:"subnetmask"`
	MTU        int32    `json:"mtu"`
	Network    string   `json:"network"`
	Subnetwork string   `json:"subnetwork"`
	IPAliases  []string `json:"ipAliases"`
}

// MetadataClient queries the GCE instance Metadata Server for NIC and Dynamic NIC details.
type MetadataClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewMetadataClient constructs a MetadataClient pointing at the standard GCE Metadata Server.
func NewMetadataClient() *MetadataClient {
	return &MetadataClient{
		BaseURL: defaultMetadataBaseURL,
		HTTPClient: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (m *MetadataClient) getJSON(ctx context.Context, path string, out any) (int, error) {
	url := strings.TrimRight(m.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := m.HTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("query GCE metadata %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, fmt.Errorf("metadata server %s status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode metadata %s: %w", path, err)
	}
	return resp.StatusCode, nil
}

// GetNetworkInterfaces fetches all parent vNICs from /instance/network-interfaces/?recursive=true.
func (m *MetadataClient) GetNetworkInterfaces(ctx context.Context) ([]MetadataNIC, error) {
	var nics []MetadataNIC
	if _, err := m.getJSON(ctx, "/instance/network-interfaces/?recursive=true", &nics); err != nil {
		return nil, err
	}
	return nics, nil
}

// GetVLANNetworkInterfaces fetches all Dynamic NICs from /instance/vlan-network-interfaces/?recursive=true.
// The returned map is keyed by parent NIC index (e.g. "0") -> VLAN ID (e.g. "42").
func (m *MetadataClient) GetVLANNetworkInterfaces(ctx context.Context) (map[string]map[string]MetadataVLANInterface, error) {
	var vlans map[string]map[string]MetadataVLANInterface
	status, err := m.getJSON(ctx, "/instance/vlan-network-interfaces/?recursive=true", &vlans)
	if err != nil {
		if status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	return vlans, nil
}

// LookupDynamicNIC finds the parent NIC metadata and the specific VLAN subinterface metadata
// for (parentNIC, vlanID), where parentNIC is e.g. "nic0".
func (m *MetadataClient) LookupDynamicNIC(ctx context.Context, parentNIC string, vlanID int64) (parent *MetadataNIC, vlan *MetadataVLANInterface, err error) {
	nics, err := m.GetNetworkInterfaces(ctx)
	if err != nil {
		return nil, nil, err
	}
	idx, err := parseNICIndex(parentNIC)
	if err != nil {
		return nil, nil, err
	}
	if idx < 0 || idx >= len(nics) {
		return nil, nil, fmt.Errorf("parent NIC %q (index %d) out of range (have %d NICs)", parentNIC, idx, len(nics))
	}
	p := nics[idx]

	vlanMap, err := m.GetVLANNetworkInterfaces(ctx)
	if err != nil {
		return &p, nil, err
	}
	idxKey := strconv.Itoa(idx)
	vlanKey := strconv.FormatInt(vlanID, 10)
	if byVLAN, ok := vlanMap[idxKey]; ok {
		if v, ok := byVLAN[vlanKey]; ok {
			vc := v
			return &p, &vc, nil
		}
		for _, v := range byVLAN {
			if v.VLAN == vlanID {
				vc := v
				return &p, &vc, nil
			}
		}
	}
	return &p, nil, nil
}

func parseNICIndex(parentNIC string) (int, error) {
	if !strings.HasPrefix(parentNIC, "nic") {
		return 0, fmt.Errorf("unexpected parent NIC name %q (expected nic<N>)", parentNIC)
	}
	return strconv.Atoi(strings.TrimPrefix(parentNIC, "nic"))
}
