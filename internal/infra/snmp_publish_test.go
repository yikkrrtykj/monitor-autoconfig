package infra_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

func TestSNMPTargetDirPublishAndCleanup(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "snmp-targets")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := infra.OpenSNMPTargetDir(filepath.Join(base, "librenms+grafana", "t")); err == nil {
		t.Fatal("accepted V1 overlap path")
	}

	dir, err := infra.OpenSNMPTargetDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	cfgs := []infra.Config{
		{
			WorkspaceID: "ws-standalone",
			Firewall: &infra.Firewall{
				Name:   "fw-ha",
				VIP:    "192.0.2.2",
				HAMode: "active_standby",
				Units: []infra.UnitFile{
					{Name: "fw-a", Address: "192.0.2.11"},
					{Name: "fw-b", Address: "192.0.2.12"},
				},
			},
			ISP: infra.ISPConfig{
				Lines: []infra.ISPLineFile{{Name: "isp-1", MetricTarget: "192.0.2.2", MetricIfIndex: 1}},
			},
			VLANs: []infra.VLAN{{
				ID:        "vlan:10",
				Interface: "Vlan10",
				VLANFile:  infra.VLANFile{Name: "prod-vlan", Purpose: "production", Target: "192.0.2.20", VLAN: 10},
			}},
			Resources: []infra.Resource{{
				ID:           "res:core",
				ResourceFile: infra.ResourceFile{Name: "core-1", Address: "192.0.2.1", Vendor: "cisco"},
			}},
		},
	}
	if err := dir.Sync(cfgs); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(infra.StandaloneSNMPJobs) {
		t.Fatalf("expected %d snmp target files, got %d (%v)", len(infra.StandaloneSNMPJobs), len(entries), entries)
	}

	haRaw, err := os.ReadFile(dir.FilePath("infra-fw-ha-snmp", "ws-standalone"))
	if err != nil || !strings.Contains(string(haRaw), "192.0.2.11") || !strings.Contains(string(haRaw), "192.0.2.12") {
		t.Fatalf("unexpected HA targets: err=%v body=%s", err, haRaw)
	}
	resRaw, err := os.ReadFile(dir.FilePath("infra-switch-resources", "ws-standalone"))
	if err != nil || !strings.Contains(string(resRaw), "192.0.2.1") {
		t.Fatalf("unexpected resource targets: err=%v body=%s", err, resRaw)
	}

	// Clearing active Workspaces removes all managed files.
	if err := dir.Sync(nil); err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected orphan files removed, got %v", entries)
	}
}
