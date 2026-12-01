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
	if err := json.Unmarshal(read(t, "fixtures/v1/v1.0.1/stage-layout.json"), &frozen); err != nil {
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

// leafPaths lists every generic path of a parsed V1 document.
func leafPaths(prefix string, v any, out map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 && prefix != "" {
			out[prefix] = true
		}
		for k, child := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			leafPaths(p, child, out)
		}
	case []any:
		out[prefix] = true
		for _, item := range t {
			if m, ok := item.(map[string]any); ok {
				for k, child := range m {
					leafPaths(prefix+"[]."+k, child, out)
				}
			}
		}
	default:
		out[prefix] = true
	}
}

// F-06: every V1 path receives exactly one classification; sensitive values
// never appear in the plan or the stored report.
func TestEveryV1PathIsClassifiedAndSecretsNeverLeave(t *testing.T) {
	sources := []string{
		"librenms+grafana/event-config.example.yml",
		"librenms+grafana/tests/fixtures/config/event-config-v0.yml",
		"librenms+grafana/tests/fixtures/config/event-config-v1.yml",
		"librenms+grafana/tests/fixtures/config/event-config-extra-fields.yml",
		"librenms+grafana/tests/fixtures/config/event-config-future-v2.yml",
		"fixtures/v2/v1-import/event-config-bc.yml",
		"fixtures/v2/v1-import/event-config-edge.yml",
	}
	valid := map[v1import.Status]bool{v1import.StatusMigrated: true, v1import.StatusTransformed: true, v1import.StatusDeferred: true,
		v1import.StatusRetired: true, v1import.StatusSensitiveExcluded: true, v1import.StatusUnsupported: true, v1import.StatusInvalid: true}
	for _, src := range sources {
		raw := read(t, src)
		plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: raw})
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		parsed, _ := v1import.ParseSimpleYAML(string(raw))
		paths := map[string]bool{}
		leafPaths("", normalise(t, parsed), paths)
		classified := map[string]bool{}
		for _, e := range plan.Mapping {
			if !valid[e.Status] {
				t.Fatalf("%s: %s has invalid status %q", src, e.Path, e.Status)
			}
			classified[e.Path] = true
		}
		for p := range paths {
			covered := classified[p]
			// A path inside a retained opaque value is covered by it.
			for c := range classified {
				covered = covered || strings.HasPrefix(p, c+".")
			}
			if !covered {
				t.Errorf("%s: path %s has no classification", src, p)
			}
		}
		// Every value under a SENSITIVE_EXCLUDED path is absent from the plan.
		report, _ := json.Marshal(plan)
		doc := normalise(t, parsed).(map[string]any)
		checkedSecrets := 0
		for _, e := range plan.Mapping {
			if e.Status != v1import.StatusSensitiveExcluded {
				continue
			}
			parts := strings.Split(e.Path, ".")
			var cur any = doc
			for _, part := range parts {
				m, _ := cur.(map[string]any)
				cur = m[part]
			}
			if value, ok := cur.(string); ok && len(value) >= 3 {
				checkedSecrets++
				if strings.Contains(string(report), value) {
					t.Errorf("%s: sensitive value of %s present in plan", src, e.Path)
				}
			}
		}
		if strings.HasSuffix(src, "edge.yml") && checkedSecrets == 0 {
			t.Fatalf("%s: positive control found no sensitive values to check", src)
		}
	}
}

func TestEdgeCasesFollowV1Semantics(t *testing.T) {
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: read(t, "fixtures/v2/v1-import/event-config-edge.yml")})
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]v1import.Status{}
	for _, e := range plan.Mapping {
		status[e.Path] = e.Status
	}
	want := map[string]v1import.Status{
		"custom_extension.api_key":            v1import.StatusSensitiveExcluded,
		"custom_extension.note":               v1import.StatusUnsupported,
		"isp.max_bandwidth_mbps":              v1import.StatusDeferred,
		"devices.switches[].ip":               v1import.StatusTransformed,
		"networks.firewall_management_ranges": v1import.StatusDeferred,
		"event.name":                          v1import.StatusMigrated,
	}
	for path, s := range want {
		if status[path] != s {
			t.Errorf("%s: %q want %q", path, status[path], s)
		}
	}
	// Unbounded integers stay exact (Python int semantics).
	if got := v1import.Number(plan.Deferred["isp.max_bandwidth_mbps"]); got != "123456789012345678901234567890" {
		t.Fatalf("big integer: %v", plan.Deferred["isp.max_bandwidth_mbps"])
	}
	// Unicode digits are integers as in Python.
	if got := v1import.Number(plan.Deferred["networks.player_vlan"]); got != "40" {
		t.Fatalf("unicode digits: %v", plan.Deferred["networks.player_vlan"])
	}
	if plan.Deferred["networks.firewall_management_ranges"] != "192.168.9.0/24" {
		t.Fatal("V1 legacy fallback must be recorded")
	}
	// Legacy "switches" seeds stage switches like V1 normalize_config.
	if len(plan.Seeds) != 1 || plan.Seeds[0].Role != "stage" || plan.Seeds[0].Name != "legacy-stage" {
		t.Fatalf("seeds: %+v", plan.Seeds)
	}
	// A single quote character is an empty string in V1.
	parsed, err := v1import.ParseSimpleYAML("a: '\nb: 9" + strings.Repeat("9", 400) + ".5\n")
	if err == nil {
		t.Fatalf("float overflow must be rejected (V1 yields inf, which JSON cannot carry): %v", parsed)
	}
	parsed, err = v1import.ParseSimpleYAML("a: '\n")
	if err != nil || parsed.(map[string]any)["a"] != "" {
		t.Fatalf("single quote: %v %v", parsed, err)
	}
}

// Reviewer mutants M31 and M33: an invalid VLAN entry is reported (Issue and
// INVALID mapping entry), never silently dropped; a DNS state with a
// duplicated generation is rejected with an issue, never imported.
func TestInvalidEntriesAndDuplicateDNSGenerationsAreReported(t *testing.T) {
	config := []byte("schema_version: 1\nevent:\n  name: E\ntraffic:\n  business_vlans:\n    - name: Good\n      target_ip: 192.0.2.20\n      vlan: 20\n    - name: Bad\n      target_ip: 192.0.2.21\n      vlan: 5000\n")
	dup := []byte(`{"generation":3,"rows":{},"schema":1,"segments":[` +
		`{"address":"p.example.test","end":1700000600.0,"generation":2,"id":"dns-a","ip":"198.51.100.5","start":1700000000.0},` +
		`{"address":"p.example.test","end":null,"generation":2,"id":"dns-a","ip":"198.51.100.7","start":1700000600.0}]}`)
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: config, DNSState: dup})
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Settings.BusinessVLAN.Mappings; len(got) != 1 || got[0].Name != "Good" {
		t.Fatalf("valid mapping must be kept, invalid one excluded: %+v", got)
	}
	var vlanIssue, dnsIssue, invalidEntry bool
	for _, issue := range plan.Issues {
		vlanIssue = vlanIssue || (issue.Field == "traffic.business_vlans[1]" && issue.Problem == "invalid VLAN" && issue.Action == "needs_decision")
		dnsIssue = dnsIssue || (issue.Field == "custom-ping-dns.json" && strings.Contains(issue.Problem, "duplicated"))
	}
	for _, e := range plan.Mapping {
		invalidEntry = invalidEntry || (e.Path == "traffic.business_vlans[1]" && e.Status == v1import.StatusInvalid)
	}
	if !vlanIssue || !invalidEntry {
		t.Fatalf("invalid VLAN must be reported as issue and INVALID entry: %+v", plan.Issues)
	}
	if !dnsIssue || len(plan.DNSTargets) != 0 {
		t.Fatalf("duplicate DNS generation must be rejected with an issue: %+v %+v", plan.Issues, plan.DNSTargets)
	}
}
