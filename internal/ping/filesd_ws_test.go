package ping

import (
	"encoding/json"
	"testing"
)

// Custom Ping targets carry the publishing Workspace as __meta_workspace_id
// so a Standalone Prometheus can store it (archive scope evidence); without
// it every Custom Ping series would be unattributed and block a complete
// archive.
func TestCustomFileSDCarriesWorkspaceMeta(t *testing.T) {
	body, err := FileSD("ws-a", []PublishTarget{{ID: "c1", Name: "dns", IP: "192.0.2.10", Group: "g", Revision: 3, Generation: 2}})
	if err != nil {
		t.Fatal(err)
	}
	var groups []struct {
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(body, &groups); err != nil || len(groups) != 1 {
		t.Fatalf("%s %v", body, err)
	}
	if l := groups[0].Labels; l["__meta_workspace_id"] != "ws-a" || l["custom_id"] != "c1" || l["workspace_id"] != "" {
		t.Fatalf("labels: %v", l)
	}
}
