package ping_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

func TestInfraTargetDirPublishAndExclusions(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "targets")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ping.OpenInfraTargetDir("/librenms+grafana/targets"); err == nil {
		t.Fatal("accepted V1 path")
	}
	if _, err := ping.OpenInfraTargetDir(filepath.Join(base, "librenms+grafana", "t")); err == nil {
		t.Fatal("accepted nested V1 path")
	}

	dir, err := ping.OpenInfraTargetDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	cfgs := []ping.Config{
		{
			WorkspaceID: "ws-standalone",
			Targets: []ping.TargetFile{
				{Job: "infra-core-ping", Address: "192.0.2.1", Name: "core-1"},
				{Job: "infra-isp-ping", Address: "203.0.113.1", Name: "isp-a"},
				// AP auto-publish MUST remain off; player/custom belong to other dirs.
				{Job: "infra-ap-ping", Address: "192.0.2.50", Name: "ap-1"},
				{Job: "player-ping", Address: "10.10.1.11", Name: "seat-1"},
				{Job: "custom-ping", Address: "198.51.100.1", Name: "custom-1"},
			},
		},
	}
	if err := dir.Sync(cfgs); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 infra files, got %d (%v)", len(entries), entries)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.Contains(name, "ap-ping") || strings.Contains(name, "player") || strings.Contains(name, "custom") {
			t.Fatalf("forbidden job published: %s", name)
		}
		raw, err := os.ReadFile(filepath.Join(sub, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "192.0.2.50") || strings.Contains(string(raw), "10.10.1.11") {
			t.Fatalf("excluded target leaked into %s: %s", name, raw)
		}
	}

	// RenderInfraFileSD explicitly rejects AP job.
	if _, err := ping.RenderInfraFileSD("ws-standalone", "infra-ap-ping", cfgs[0].Targets); err == nil {
		t.Fatal("RenderInfraFileSD accepted infra-ap-ping")
	}

	// Deactivating Workspace removes all managed infra files.
	if err := dir.Sync(nil); err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected orphan files removed, remaining: %v", entries)
	}
}
