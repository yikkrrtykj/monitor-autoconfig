package v1import_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

var root = filepath.Join("..", "..")

func read(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func normalise(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	json.Unmarshal(raw, &out)
	return out
}

// The Go parser must match V1's own parse_simple_yaml (golden produced by
// tools/v2/v1_golden.py, checked against V1 in CI).
func TestParserMatchesV1Golden(t *testing.T) {
	var golden map[string]any
	if err := json.Unmarshal(read(t, "fixtures/v2/v1-import/golden.json"), &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden) < 6 {
		t.Fatalf("golden covers only %d inputs", len(golden))
	}
	for path, want := range golden {
		got, err := v1import.ParseSimpleYAML(string(read(t, path)))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if !reflect.DeepEqual(normalise(t, got), want) {
			g, _ := json.Marshal(normalise(t, got))
			w, _ := json.Marshal(want)
			t.Fatalf("%s differs from V1 parser:\n go:  %s\n v1:  %s", path, g, w)
		}
	}
}

func TestParserEdgeCases(t *testing.T) {
	got, err := v1import.ParseSimpleYAML("a: 'it''s' # comment\nb: \"x#y\"\nc: yes\nd: ~\ne: -3\nf: 1.50\ng: []\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"a": "it's", "b": "x#y", "c": true, "d": nil, "e": float64(-3), "f": 1.5, "g": []any{}}
	if !reflect.DeepEqual(normalise(t, got), normalise(t, want)) {
		t.Fatalf("edge cases: %v", got)
	}
	if _, err := v1import.ParseSimpleYAML("a: 1\n  bad line\n"); err == nil {
		t.Fatal("malformed document accepted")
	}
}

func TestStageLayoutsMatchFrozenFixture(t *testing.T) {
	var frozen map[string][][]int
	if err := json.Unmarshal(read(t, "fixtures/v1/v1.0.0/stage-layout.json"), &frozen); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"tournament-64-2layer", "tournament-64-233", "tournament-64-332"} {
		if !reflect.DeepEqual(v1import.StageLayouts[id], frozen[id]) {
			t.Fatalf("%s physical order differs: %v vs %v", id, v1import.StageLayouts[id], frozen[id])
		}
	}
}

func TestImportKeepsConfiguredModulesAndReportsEverything(t *testing.T) {
	plan, err := v1import.BuildPlan(v1import.Inputs{
		EventConfig: read(t, "fixtures/v2/v1-import/event-config-bc.yml"),
		DNSState:    read(t, "fixtures/v2/v1-import/custom-ping-dns.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := plan.Settings
	if !s.RemoteOB.Enabled || s.RemoteOB.Status() != "configured" || len(s.RemoteOB.Mappings) != 1 ||
		s.RemoteOB.Mappings[0].Interface != "tunnel1" || s.RemoteOB.Source != "v1-import" {
		t.Fatalf("Remote OB lost: %+v", s.RemoteOB)
	}
	if s.RemoteOB.Mappings[0].Label != "Configured ISP (not observed)" {
		t.Fatal("configured ISP label must be kept as a label")
	}
	if !s.BusinessVLAN.Enabled || len(s.BusinessVLAN.Mappings) != 1 || s.BusinessVLAN.Mappings[0].Interface != "Vlan20" {
		t.Fatalf("Business VLAN lost: %+v", s.BusinessVLAN)
	}
	issues := map[string]string{}
	for _, i := range plan.Issues {
		issues[i.Field] = i.Action
	}
	if issues["traffic.business_vlans[1]"] != "needs_decision" {
		t.Fatalf("invalid entry silently dropped: %+v", plan.Issues)
	}
	for _, secret := range []string{"snmp.community", "unifi.password", "alerts.feishu_app_secret"} {
		if issues[secret] != "not_imported" {
			t.Fatalf("credential %s not reported: %+v", secret, plan.Issues)
		}
	}
	report, _ := json.Marshal(plan)
	for _, value := range []string{"fixture-community", "fixture-password", "fixture-secret"} {
		if strings.Contains(string(report), value) {
			t.Fatalf("credential value %q copied into the import plan", value)
		}
	}
	if s.StageLayout != "tournament-64-233" || !reflect.DeepEqual(s.StageGroups, [][]int{{11, 12, 13, 14, 15, 16}, {5, 6, 7, 8, 9, 10}, {1, 2, 3, 4}}) {
		t.Fatalf("stage order: %s %v", s.StageLayout, s.StageGroups)
	}
	if len(plan.Seeds) != 3 || plan.Seeds[0].Role != "core" || plan.Seeds[1].Role != "firewall" || plan.Seeds[2].Role != "stage" {
		t.Fatalf("seeds: %+v", plan.Seeds)
	}
	// Wireless: retained capabilities explicit, retired models not imported.
	if plan.Wireless.Kept["unifi_enabled"] != true || plan.Wireless.Kept["wireless_vlan"] != "41" ||
		!strings.Contains(plan.Wireless.Kept["ap_icmp"].(string), "not in DEVICE_DOWN_JOBS") {
		t.Fatalf("kept wireless: %+v", plan.Wireless.Kept)
	}
	if len(plan.Wireless.Retired) != 5 {
		t.Fatalf("retired list: %v", plan.Wireless.Retired)
	}
	for _, forbidden := range []string{"ap_placement", "placement_evidence", "ap_topology"} {
		if strings.Contains(string(report), `"`+forbidden) {
			t.Fatalf("retired AP placement model %s appears in the plan", forbidden)
		}
	}
	// DNS generations keep their identities and windows.
	if len(plan.DNSTargets) != 1 {
		t.Fatalf("dns targets: %+v", plan.DNSTargets)
	}
	dns := plan.DNSTargets[0]
	if *dns.CurrentGeneration != 3 || len(dns.Generations) != 2 || dns.Generations[0].Generation != 2 ||
		dns.Generations[0].End == nil || dns.Generations[1].End != nil || dns.Generations[1].IP != "198.51.100.7" {
		t.Fatalf("dns generations: %+v", dns)
	}
}

func TestEmptyMappingsStayDisabledAndNewWorkspaceDefaultsOff(t *testing.T) {
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: read(t, "librenms+grafana/event-config.example.yml")})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Settings.RemoteOB.Enabled || plan.Settings.BusinessVLAN.Enabled {
		t.Fatal("V1 with no mappings must import disabled")
	}
	if d := workspace.DefaultSettings(); d.RemoteOB.Enabled || d.RemoteOB.Source != "v2-default" {
		t.Fatalf("new workspace default: %+v", d.RemoteOB)
	}
	// Enabled without valid mappings is Unconfigured, not hidden.
	m := workspace.Module{Enabled: true}
	if m.Status() != "unconfigured" {
		t.Fatal("enabled module without mappings must be unconfigured")
	}
}

func TestBadDNSStateIsReportedNotGuessed(t *testing.T) {
	bad := `{"schema":1,"generation":1,"rows":{},"segments":[{"id":"a","address":"x","ip":"198.51.100.1","generation":2,"start":1,"end":null}]}`
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: read(t, "librenms+grafana/event-config.example.yml"), DNSState: []byte(bad)})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.DNSTargets) != 0 || plan.Issues[len(plan.Issues)-1].Field != "custom-ping-dns.json" {
		t.Fatalf("invalid generation history accepted: %+v", plan)
	}
}

func TestApplyIsAtomic(t *testing.T) {
	s := testutil.Store(t)
	plan, err := v1import.BuildPlan(v1import.Inputs{
		EventConfig: read(t, "fixtures/v2/v1-import/event-config-bc.yml"),
		DNSState:    read(t, "fixtures/v2/v1-import/custom-ping-dns.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := v1import.Apply(ctx, s, "imported", "Imported", "admin", plan, testutil.Clock(0)); err != nil {
		t.Fatal(err)
	}
	settings, rev, err := workspace.New(s).Settings(ctx, "imported")
	if err != nil || rev != 1 || !settings.RemoteOB.Enabled || settings.StageLayout != "tournament-64-233" {
		t.Fatalf("imported settings: %+v rev=%d err=%v", settings, rev, err)
	}
	var generations int
	s.Reader().QueryRow(`SELECT count(*) FROM dns_generations WHERE workspace_id='imported'`).Scan(&generations)
	if generations != 2 {
		t.Fatalf("dns generations stored: %d", generations)
	}
	// A failing import (duplicate DNS generation) leaves no Workspace behind.
	broken := plan
	broken.DNSTargets = append(append([]v1import.DNSTarget{}, plan.DNSTargets...), v1import.DNSTarget{ID: "dns-b", Address: "b.example.test",
		Generations: []v1import.DNSGeneration{{Generation: 2, IP: "198.51.100.9", Start: 1}}})
	if _, err := v1import.Apply(ctx, s, "broken", "Broken", "admin", broken, testutil.Clock(1)); err == nil {
		t.Fatal("conflicting generation accepted")
	}
	if _, err := workspace.New(s).Get(ctx, "broken"); !apperr.Is(err, apperr.CodeNotFound) {
		t.Fatalf("failed import left a workspace: %v", err)
	}
}
