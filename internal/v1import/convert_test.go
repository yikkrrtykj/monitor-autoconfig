package v1import

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
)

func fullInputs(t *testing.T) Inputs {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "v2", "v1-import", "full", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return Inputs{EventConfig: read("event-config.yml"), Env: read("v1.env"), CustomPing: read("custom-ping.json"), DNSState: read("custom-ping-dns.json")}
}

// fixtureSecrets are the credential placeholders of the full fixture.
var fixtureSecrets = []string{"fixture-community", "fixture-fw-community", "fixture-password", "fixture-secret", "fixture-user", "fixture-app"}

func fieldsBySource(c Conversion) map[string][]Field {
	out := map[string][]Field{}
	for _, f := range c.Fields {
		out[f.Source] = append(out[f.Source], f)
	}
	return out
}

func testEnv(vals map[string]string) collect.Env {
	e := collect.OSEnv()
	e.Getenv = func(k string) string { return vals[k] }
	return e
}

// C-R04: the full V1 fixture converts into Schema 2 sections that the
// runtimes' own validators accept once the two Admin inputs the matrix
// names are given (HA mode, credential environment); every V1 path and
// .env key has exactly one status; no credential value leaves the import.
func TestCR04FullConversion(t *testing.T) {
	plan, err := BuildPlan(fullInputs(t))
	if err != nil {
		t.Fatal(err)
	}
	conv := plan.Conversion
	raw, _ := json.Marshal(plan)
	for _, s := range fixtureSecrets {
		if strings.Contains(string(raw), s) {
			t.Fatalf("plan leaks %q", s)
		}
	}
	allowed := map[string]bool{FieldConverted: true, FieldNeedsInput: true, FieldSensitive: true, FieldRetired: true, FieldNotApplicable: true, FieldConflict: true}
	for _, f := range conv.Fields {
		if !allowed[f.Status] || f.Note == "" {
			t.Fatalf("bad row %+v", f)
		}
	}
	// Every event-config path of the F-06 mapping is covered.
	norm := func(s string) string {
		if i := strings.Index(s, " ("); i > 0 {
			s = s[:i]
		}
		return indexPattern.ReplaceAllString(s, "[]")
	}
	for _, e := range plan.Mapping {
		ok := false
		for _, f := range conv.Fields {
			n := norm(f.Source)
			if n == e.Path || strings.HasPrefix(e.Path, n+".") || strings.HasPrefix(e.Path, n+"[") || strings.HasPrefix(n, e.Path+".") || strings.HasPrefix(n, e.Path+"[") {
				ok = true
			}
		}
		if !ok {
			t.Errorf("mapping path %s has no conversion row", e.Path)
		}
	}
	// Every .env key has a row; sensitive keys are sensitive_not_imported.
	by := fieldsBySource(conv)
	for k := range parseEnv(fullInputs(t).Env) {
		rows := by[".env "+k]
		switch k {
		case "PLAYER_STATIC_TARGETS", "BIGSCREEN_STAGE_DEVICE_FILTER", "PLATFORM_CUSTOM_PING_ALLOWED_CIDRS", "PLATFORM_CUSTOM_PING_DNS_ENABLED":
			if len(rows) != 1 {
				t.Errorf(".env %s rows %v", k, rows)
			}
		case "BIGSCREEN_PING_QUALITY_LOSS_PCT", "BIGSCREEN_PING_QUALITY_RTT_MS":
			if len(by[".env BIGSCREEN_PING_QUALITY_*"]) != 1 {
				t.Errorf("quality rows %v", by[".env BIGSCREEN_PING_QUALITY_*"])
			}
		case "ISP_GATEWAY_AUTO_DISCOVER", "BIGSCREEN_ISP_AUTO_DISCOVER":
		default:
			if len(rows) != 1 {
				t.Errorf(".env %s rows %v", k, rows)
			}
		}
	}
	for _, k := range []string{".env SNMP_COMMUNITY", ".env FIREWALL_SNMP_COMMUNITY", ".env UNIFI_CONTROLLER_PASS", ".env FEISHU_APP_SECRET", "snmp.community", "unifi.password", "unifi.user", "alerts.feishu_app_secret"} {
		if r := by[k]; len(r) != 1 || r[0].Status != FieldSensitive {
			t.Errorf("%s: %+v", k, r)
		}
	}
	for k, want := range map[string]string{".env BIGSCREEN_AP_PLACEMENT_ENABLED": FieldRetired, "topology.data_source": FieldRetired,
		".env EVENT_NAME": FieldNotApplicable, "incident history (V1 alert/feishu state)": FieldNotApplicable, "event.team_orders.tournament-6": FieldNeedsInput} {
		if r := by[k]; len(r) != 1 || r[0].Status != want {
			t.Errorf("%s: %+v want %s", k, r, want)
		}
	}
	// Critical rows: the HA mode and the two credentials.
	if conv.Blocking != 3 {
		t.Fatalf("blocking %d: %+v", conv.Blocking, conv.Fields)
	}

	// Collection: the runtime validator accepts it once the credentials are
	// provided, and refuses it without them.
	var cf collect.WorkspaceFile
	if err := json.Unmarshal(conv.Collection, &cf); err != nil {
		t.Fatal(err)
	}
	cf.ID = "cand"
	if _, err := collect.ValidateWorkspace(cf, testEnv(nil)); err == nil {
		t.Fatal("collection validated without credentials")
	}
	cw, err := collect.ValidateWorkspace(cf, testEnv(map[string]string{CredentialEnv: "x", CredentialEnvFirewall: "y"}))
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, tg := range cw.Targets {
		roles[tg.Address.String()] = tg.Role
		if tg.Role == "core" && !tg.Capabilities["arp"] || tg.Role == "stage" && !tg.Capabilities["fdb"] || tg.Role == "firewall" && (!tg.Capabilities["wan"] || tg.CredentialName != CredentialSNMPFirewall) {
			t.Fatalf("target %+v", tg)
		}
	}
	if len(roles) != 5 || roles["192.0.2.1"] != "core" || roles["192.0.2.11"] != "stage" || roles["192.0.2.21"] != "access" || roles["192.0.2.33"] != "firewall" {
		t.Fatalf("collection roles %v", roles)
	}
	if strings.Contains(string(conv.Collection), "203.0.113.10") || strings.Contains(string(conv.Collection), "workspace_id") {
		t.Fatalf("collection: %s", conv.Collection)
	}

	// Infra: frozen ISP model (VIP discovery, names/WAN IPs as metadata),
	// HA units, capacity per name and wildcard; valid once ha_mode is set.
	var inf infra.WorkspaceFile
	if err := json.Unmarshal(conv.Infra, &inf); err != nil {
		t.Fatal(err)
	}
	inf.ID = "cand"
	if _, err := infra.Validate(inf); err == nil || !strings.Contains(err.Error(), "ha_mode") {
		t.Fatalf("infra without HA mode: %v", err)
	}
	inf.Firewall.HAMode = "active_standby"
	ic, err := infra.Validate(inf)
	if err != nil {
		t.Fatal(err)
	}
	if !ic.ISP.AutoDiscovery || len(ic.ISP.DiscoveryTargets) != 1 || ic.ISP.DiscoveryTargets[0] != "192.0.2.33" || len(ic.Firewall.Units) != 2 || ic.Firewall.VIP != "192.0.2.33" {
		t.Fatalf("infra: %+v", ic)
	}
	if len(ic.ISP.Lines) != 2 || ic.ISP.Lines[0].Name != "Telecom" || ic.ISP.Lines[0].WANIP != "203.0.113.2" || ic.ISP.Lines[0].Gateway != "203.0.113.1" || ic.ISP.Lines[0].MetricTarget != "" {
		t.Fatalf("lines: %+v", ic.ISP.Lines)
	}
	caps := map[string]float64{}
	for _, c := range ic.ISP.Capacity {
		caps[c.ISP] = *c.DownMbps
		if c.UpMbps == nil || *c.UpMbps != *c.DownMbps {
			t.Fatalf("capacity %+v", c)
		}
	}
	if caps["Telecom"] != 500 || caps["*"] != 1000 || len(caps) != 2 {
		t.Fatalf("capacity %v", caps)
	}
	if ic.ICMP.Quality.LossPct == nil || *ic.ICMP.Quality.LossPct != 4 || *ic.ICMP.Quality.RTTMs != 40 || len(ic.Tunnels) != 1 || len(ic.VLANs) != 1 || ic.Wireless.Enabled {
		t.Fatalf("infra icmp/traffic/wireless: %+v", ic)
	}

	// Monitor: Ping targets per V1 job, thresholds, stage terms, custom
	// policy (player networks reserved, publication off), players.
	var mf ping.WorkspaceFile
	if err := json.Unmarshal(conv.Monitor, &mf); err != nil {
		t.Fatal(err)
	}
	pc, err := ping.Validate("cand", mf)
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string]string{}
	for _, tg := range pc.Targets {
		jobs[tg.Address] = tg.Job
	}
	for addr, job := range map[string]string{"192.0.2.1": "infra-core-ping", "192.0.2.11": "infra-dist-ping", "192.0.2.21": "infra-dist-ping",
		"192.0.2.33": "infra-fw-ping", "192.0.2.34": "infra-fw-unit-ping", "203.0.113.1": "infra-isp-ping", "203.0.113.10": "infra-srv-ping"} {
		if jobs[addr] != job {
			t.Errorf("ping %s: %q want %q", addr, jobs[addr], job)
		}
	}
	if pc.ThresholdSource != "configured" || pc.LossPct != 4 || len(pc.StageTerms) != 2 || !pc.Custom.Enabled || pc.Custom.Publish ||
		len(pc.Custom.ReservedCIDRs) != 2 || len(pc.Custom.AllowedCIDRs) != 1 || len(pc.Custom.Nameservers) != 0 {
		t.Fatalf("ping config %+v", pc)
	}
	pl, err := players.Parse(pc.Players)
	if err != nil {
		t.Fatal(err)
	}
	if !pl.Enabled || pl.Layout.ID != "tournament-64-233" || pl.Order[0] != 2 || pl.Order[1] != 1 || len(pl.Static) != 3 || !pl.FDBIDs[40] ||
		len(pl.WiredCIDRs) != 1 || len(pl.WirelessCIDRs) != 1 || len(pl.Warnings) != 0 {
		t.Fatalf("players %+v", pl)
	}
	nets := map[string]string{}
	for _, e := range pl.Static {
		nets[e.Address] = e.Network
	}
	if nets["198.51.100.11"] != players.NetworkWired || nets["198.51.100.140"] != players.NetworkWireless {
		t.Fatalf("static networks %v", nets)
	}
	// Custom Ping targets are imported disabled; V1 history is separate.
	if len(conv.CustomTargets) != 2 || conv.CustomTargets[1].Kind != "dns" || !conv.CustomTargets[0].V1Enabled {
		t.Fatalf("custom %+v", conv.CustomTargets)
	}
	if !conv.Unpoller || conv.UnpollerURL != "https://unifi.example.test:8443" {
		t.Fatalf("unpoller %v %q", conv.Unpoller, conv.UnpollerURL)
	}
}

func withEvent(t *testing.T, edit func(string) string) Inputs {
	in := fullInputs(t)
	in.EventConfig = []byte(edit(string(in.EventConfig)))
	return in
}

// C-R04 counterexamples: conflicts are reported critical and never
// converted silently.
func TestCR04ConflictsAreCriticalAndNotConverted(t *testing.T) {
	t.Run("address configured twice", func(t *testing.T) {
		plan, err := BuildPlan(withEvent(t, func(s string) string { return strings.Replace(s, "ip: 192.0.2.21", "ip: 192.0.2.11", 1) }))
		if err != nil {
			t.Fatal(err)
		}
		r := fieldsBySource(plan.Conversion)["devices.access_switches[0].ip"]
		if len(r) != 1 || r[0].Status != FieldConflict || !r[0].Critical {
			t.Fatalf("conflict row %+v", r)
		}
		if strings.Count(string(plan.Conversion.Collection), `"192.0.2.11"`) != 1 {
			t.Fatalf("duplicate target converted: %s", plan.Conversion.Collection)
		}
	})
	t.Run("auto discovery alias disagrees", func(t *testing.T) {
		in := fullInputs(t)
		in.Env = []byte(strings.Replace(string(in.Env), "ISP_GATEWAY_AUTO_DISCOVER=true", "ISP_GATEWAY_AUTO_DISCOVER=false", 1))
		plan, err := BuildPlan(in)
		if err != nil {
			t.Fatal(err)
		}
		r := fieldsBySource(plan.Conversion)[".env ISP_GATEWAY_AUTO_DISCOVER"]
		if len(r) != 1 || r[0].Status != FieldConflict || !r[0].Critical || plan.Conversion.Blocking != 4 {
			t.Fatalf("alias conflict %+v blocking %d", r, plan.Conversion.Blocking)
		}
	})
	t.Run("HA unit uses the VIP", func(t *testing.T) {
		plan, err := BuildPlan(withEvent(t, func(s string) string { return strings.Replace(s, "unit_snmp: 192.0.2.34", "unit_snmp: 192.0.2.33", 1) }))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range fieldsBySource(plan.Conversion)["devices.firewall.unit_snmp"] {
			found = found || f.Status == FieldConflict && f.Critical
		}
		if !found {
			t.Fatalf("rows %+v", plan.Conversion.Fields)
		}
	})
	t.Run("no HA units", func(t *testing.T) {
		plan, err := BuildPlan(withEvent(t, func(s string) string { return strings.Replace(s, "    unit_snmp: 192.0.2.34,192.0.2.35\n", "", 1) }))
		if err != nil {
			t.Fatal(err)
		}
		var inf infra.WorkspaceFile
		_ = json.Unmarshal(plan.Conversion.Infra, &inf)
		inf.ID = "x"
		if inf.Firewall != nil {
			t.Fatalf("firewall without units converted: %+v", inf.Firewall)
		}
		if _, err := infra.Validate(inf); err != nil {
			t.Fatal(err)
		}
		if plan.Conversion.Blocking != 2 {
			t.Fatalf("blocking %d", plan.Conversion.Blocking)
		}
	})
	t.Run("repeated ISP name", func(t *testing.T) {
		plan, err := BuildPlan(withEvent(t, func(s string) string { return strings.Replace(s, "name: Unicom", "name: telecom", 1) }))
		if err != nil {
			t.Fatal(err)
		}
		r := fieldsBySource(plan.Conversion)["isp.links[1].name"]
		if len(r) != 1 || r[0].Status != FieldConflict || !r[0].Critical || strings.Contains(string(plan.Conversion.Infra), "203.0.113.6") {
			t.Fatalf("rows %+v infra %s", r, plan.Conversion.Infra)
		}
	})
	t.Run("invalid custom targets", func(t *testing.T) {
		in := fullInputs(t)
		in.CustomPing = []byte(strings.Replace(string(in.CustomPing), "6f1c2b9e-1a2b-4c3d-8e4f-0a1b2c3d4e5f", "not-a-uuid", 1))
		plan, err := BuildPlan(in)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Conversion.CustomTargets) != 1 || len(fieldsBySource(plan.Conversion)["custom-ping.json"]) != 1 {
			t.Fatalf("custom %+v", plan.Conversion.CustomTargets)
		}
	})
	t.Run("no env: no credentials guessed, thresholds V1 default", func(t *testing.T) {
		in := fullInputs(t)
		in.Env = nil
		plan, err := BuildPlan(in)
		if err != nil {
			t.Fatal(err)
		}
		var mf ping.WorkspaceFile
		_ = json.Unmarshal(plan.Conversion.Monitor, &mf)
		if mf.LossPct != nil {
			t.Fatalf("thresholds invented: %+v", mf)
		}
		pc, err := ping.Validate("x", mf)
		if err != nil || pc.ThresholdSource != "v1_default" {
			t.Fatalf("%+v %v", pc, err)
		}
	})
}

// C-R04: the .env parser keeps V1 read_env semantics and drops sensitive
// values before they leave it.
func TestCR04EnvParser(t *testing.T) {
	env := parseEnv([]byte("A=1 # c\nB=\"x # y\"\nC='q'\n# D=2\nSNMP_COMMUNITY=s3cr3t\nUNIFI_CONTROLLER_PASS=p\nE=a#b\n"))
	want := map[string]string{"A": "1", "B": "x # y", "C": "q", "SNMP_COMMUNITY": "", "UNIFI_CONTROLLER_PASS": "", "E": "a#b"}
	if len(env) != len(want) {
		t.Fatalf("%v", env)
	}
	for k, v := range want {
		if env[k] != v {
			t.Fatalf("%s=%q want %q", k, env[k], v)
		}
	}
}

// D-R03: V1 team_orders[default_layout] is the big screen's order on the
// stage; the import writes it to both the event screen (stage_groups) and
// the seat runtime (players.team_order), so the import draft passes the
// stage-consistency pre-flight.
func TestImportTeamOrderReachesTheEventStage(t *testing.T) {
	plan, err := BuildPlan(fullInputs(t))
	if err != nil {
		t.Fatal(err)
	}
	l, _ := players.LayoutByID("tournament-64-233")
	want := l.Rows([]any{2.0, 1.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0, 11.0, 12.0, 13.0, 14.0, 15.0, 16.0})
	if plan.Settings.StageLayout != "tournament-64-233" || !equalRows(plan.Settings.StageGroups, want) {
		t.Fatalf("stage groups %v, want %v", plan.Settings.StageGroups, want)
	}
	// An order that is not a permutation keeps the physical default.
	bad, err := BuildPlan(withEvent(t, func(s string) string {
		return strings.Replace(s, "      - 2\n      - 1\n", "      - 2\n      - 2\n", 1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !equalRows(bad.Settings.StageGroups, StageLayouts["tournament-64-233"]) {
		t.Fatalf("invalid order changed the stage: %v", bad.Settings.StageGroups)
	}
}

func equalRows(a, b [][]int) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
