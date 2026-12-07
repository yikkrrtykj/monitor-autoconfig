package v1import

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// MaxInputBytes bounds every V1 input file.
const MaxInputBytes = 4 << 20

// StageLayouts is the frozen V1 physical stage order (BS pages.js; fixture
// fixtures/v1/v1.0.1/stage-layout.json). Row order is top-to-bottom as built.
var StageLayouts = map[string][][]int{
	"tournament-64-2layer": {{9, 10, 11, 12, 13, 14, 15, 16}, {1, 2, 3, 4, 5, 6, 7, 8}},
	"tournament-64-233":    {{11, 12, 13, 14, 15, 16}, {5, 6, 7, 8, 9, 10}, {1, 2, 3, 4}},
	"tournament-64-332":    {{13, 14, 15, 16}, {7, 8, 9, 10, 11, 12}, {1, 2, 3, 4, 5, 6}},
	"tournament-6":         {{1, 2, 3}, {4, 5, 6}},
}

// Inputs are raw V1 files (read only). DNSState, Env (the V1 .env) and
// CustomPing (the V1 custom-ping.json manifest) are optional. Sensitive
// .env values are dropped while parsing and never reach the plan.
type Inputs struct {
	EventConfig []byte
	DNSState    []byte
	Env         []byte
	CustomPing  []byte
}

// Issue is a report item for the Owner.
type Issue struct {
	Field   string `json:"field"`
	Problem string `json:"problem"`
	Action  string `json:"action"` // kept, not_imported, needs_decision
}

// DNSGeneration is one resolved address window.
type DNSGeneration struct {
	Generation      int      `json:"generation"`
	IP              string   `json:"ip"`
	Start           float64  `json:"start"`
	End             *float64 `json:"end"`
	SampleNotBefore *float64 `json:"sample_not_before,omitempty"`
}

// DNSTarget is a custom DNS probe target and its generations.
type DNSTarget struct {
	ID                string          `json:"id"`
	Address           string          `json:"address"`
	CurrentGeneration *int            `json:"current_generation"`
	Generations       []DNSGeneration `json:"generations"`
}

// Seed is a device named in V1 configuration. Configuration only gives a
// name and address (weak evidence), so seeds never create device identity.
type Seed struct {
	Role    string `json:"role"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

// Wireless records the retirement boundary.
type Wireless struct {
	Kept    map[string]any `json:"kept"`
	Retired []string       `json:"retired_not_imported"`
}

// Plan is the import result. Mapping classifies every V1 configuration path
// (F-06); Deferred keeps the non-sensitive values of deferred paths so a later
// batch can import them without the original file. Sensitive values are never
// part of the plan.
type Plan struct {
	MappingVersion int                `json:"mapping_version"`
	Mapping        []Entry            `json:"mapping"`
	Deferred       map[string]any     `json:"deferred_values"`
	Settings       workspace.Settings `json:"settings"`
	Seeds          []Seed             `json:"device_seeds"`
	DNSTargets     []DNSTarget        `json:"dns_targets"`
	Wireless       Wireless           `json:"wireless"`
	Issues         []Issue            `json:"issues"`
	Inputs         map[string]string  `json:"inputs"`
	// Conversion is the Schema 2 aggregate content and its per-field
	// matrix (C-R04); it supersedes the DEFERRED phases of Mapping for
	// every row it converts.
	Conversion Conversion `json:"conversion"`
}

var (
	ifNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._/-]{0,62}$`)
	vlanPattern   = regexp.MustCompile(`^[0-9]{1,4}$`)
)

// RetiredWireless lists the Owner-approved retirements that are not imported.
var RetiredWireless = []string{
	"standalone /wireless page", "AP topology nodes", "AP FDB placement",
	"four-level AP evidence model", "AP placement shadow",
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func section(doc map[string]any, key string) map[string]any {
	if m, ok := doc[key].(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case nil:
		return ""
	case json.Number:
		return t.String()
	case float64:
		if t == math.Trunc(t) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprint(t)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

// BuildPlan parses V1 inputs into a plan. It never fails silently: anything
// not imported is listed in Issues.
func BuildPlan(in Inputs) (Plan, error) {
	if len(in.EventConfig) == 0 || len(in.EventConfig) > MaxInputBytes || len(in.DNSState) > MaxInputBytes ||
		len(in.Env) > MaxInputBytes || len(in.CustomPing) > MaxInputBytes {
		return Plan{}, apperr.New(apperr.CodeBadRequest, "event config is required and inputs are limited to 4 MiB")
	}
	parsed, err := ParseSimpleYAML(string(in.EventConfig))
	if err != nil {
		return Plan{}, apperr.Wrap(apperr.CodeBadRequest, "V1 event config is not parseable", err)
	}
	// Normalise numbers through JSON so YAML ints and JSON floats agree.
	raw, _ := json.Marshal(parsed)
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // V1 integers are unbounded; keep them exact
	if err := dec.Decode(&doc); err != nil {
		return Plan{}, apperr.New(apperr.CodeBadRequest, "V1 event config must be a mapping")
	}
	plan := Plan{Settings: workspace.DefaultSettings(), Seeds: []Seed{}, DNSTargets: []DNSTarget{}, Issues: []Issue{},
		Inputs: map[string]string{"event-config.yml": digest(in.EventConfig)}}
	if schema := str(doc["schema_version"]); schema != "1" {
		plan.Issues = append(plan.Issues, Issue{"schema_version", "unexpected V1 schema version " + schema, "needs_decision"})
	}
	event := section(doc, "event")
	plan.Settings.EventName = str(event["name"])
	layout := str(event["default_layout"])
	plan.Settings.StageLayout = layout
	if groups, ok := StageLayouts[layout]; ok {
		plan.Settings.StageGroups = groups
	} else if layout != "" {
		plan.Issues = append(plan.Issues, Issue{"event.default_layout", "layout " + layout + " has no frozen stage order", "needs_decision"})
	}
	// V1 team_orders[layout] is the big screen's team order on that stage;
	// the seat runtime uses the same order (D-R03: they must agree).
	if orders, ok := event["team_orders"].(map[string]any); ok {
		if order, ok := orders[layout].([]any); ok {
			if l, ok := players.LayoutByID(layout); ok {
				if rows := l.Rows(order); l.CheckRows(rows) == nil {
					plan.Settings.StageGroups = rows
				}
			}
		}
	}
	plan.Settings.RemoteOB, plan.Settings.BusinessVLAN = importTraffic(section(doc, "traffic"), &plan.Issues)
	plan.Seeds = importSeeds(section(doc, "devices"), &plan.Issues)
	plan.MappingVersion = mappingVersion
	plan.Mapping, plan.Deferred = classify(doc)
	networks := section(doc, "networks")
	if _, present := networks["firewall_management_ranges"]; !present {
		// V1 normalize_config applies a historical fallback only when the key
		// is absent; record it instead of silently changing behaviour.
		plan.Deferred["networks.firewall_management_ranges"] = "192.168.9.0/24"
		plan.Mapping = append(plan.Mapping, Entry{Path: "networks.firewall_management_ranges", Status: StatusDeferred, Phase: PhaseB,
			Retained: true, Note: "absent in V1 file; V1 legacy fallback 192.168.9.0/24 recorded"})
	}
	for _, e := range plan.Mapping {
		switch e.Status {
		case StatusSensitiveExcluded:
			plan.Issues = append(plan.Issues, Issue{e.Path, "credential or notification identifier present in V1 config; value not imported", "not_imported"})
		case StatusUnsupported:
			plan.Issues = append(plan.Issues, Issue{e.Path, "key is not part of the V1 configuration contract", "needs_decision"})
		}
	}
	// Entries rejected by validation are INVALID at their concrete path.
	for _, issue := range plan.Issues {
		if issue.Action == "needs_decision" && (strings.HasPrefix(issue.Field, "traffic.") || strings.HasPrefix(issue.Field, "devices.") ||
			issue.Field == "event.default_layout" || issue.Field == "schema_version") {
			plan.Mapping = append(plan.Mapping, Entry{Path: issue.Field, Status: StatusInvalid, Count: 1, Note: issue.Problem})
		}
	}
	sort.SliceStable(plan.Mapping, func(i, j int) bool { return plan.Mapping[i].Path < plan.Mapping[j].Path })
	unifi := section(doc, "unifi")
	plan.Wireless = Wireless{
		Kept: map[string]any{
			"unifi_enabled":       unifi["enabled"] == true,
			"unifi_sites":         str(unifi["sites"]),
			"wireless_vlan":       str(networks["wireless_vlan"]),
			"ap_icmp":             "kept: independent infra-ap-ping target generation, not in DEVICE_DOWN_JOBS",
			"unpoller_grafana":    "kept",
			"wireless_players":    "kept",
			"ap_alerts_admission": "kept",
		},
		Retired: RetiredWireless,
	}
	if len(in.DNSState) > 0 {
		plan.Inputs["custom-ping-dns.json"] = digest(in.DNSState)
		targets, err := importDNS(in.DNSState)
		if err != nil {
			plan.Issues = append(plan.Issues, Issue{"custom-ping-dns.json", err.Error(), "needs_decision"})
		} else {
			plan.DNSTargets = targets
		}
	}
	var env map[string]string
	if len(in.Env) > 0 {
		plan.Inputs[".env"] = digest(in.Env)
		env = parseEnv(in.Env)
	}
	var custom []CustomTarget
	var customErr error
	if len(in.CustomPing) > 0 {
		plan.Inputs["custom-ping.json"] = digest(in.CustomPing)
		custom, customErr = parseCustom(in.CustomPing)
		if customErr != nil {
			plan.Issues = append(plan.Issues, Issue{"custom-ping.json", customErr.Error(), "needs_decision"})
		}
	}
	plan.Conversion = convert(doc, plan.Mapping, env, len(in.Env) > 0, custom, customErr)
	return plan, nil
}

func importTraffic(traffic map[string]any, issues *[]Issue) (workspace.Module, workspace.Module) {
	remote := workspace.Module{Mappings: []workspace.Mapping{}, Source: "v1-import"}
	business := workspace.Module{Mappings: []workspace.Mapping{}, Source: "v1-import"}
	for _, domain := range []struct {
		key    string
		module *workspace.Module
	}{{"tunnels", &remote}, {"business_vlans", &business}} {
		items, ok := traffic[domain.key].([]any)
		if traffic[domain.key] != nil && traffic[domain.key] != "" && !ok {
			*issues = append(*issues, Issue{"traffic." + domain.key, "not a list", "needs_decision"})
			continue
		}
		// V1 shows a domain whenever mappings are configured; import keeps it
		// enabled even if some entries need a decision (never silently off).
		domain.module.Enabled = len(items) > 0
		if len(items) > 8 {
			*issues = append(*issues, Issue{"traffic." + domain.key, "more than 8 entries", "needs_decision"})
		}
		for i, item := range items {
			field := fmt.Sprintf("traffic.%s[%d]", domain.key, i)
			m, ok := item.(map[string]any)
			if !ok {
				*issues = append(*issues, Issue{field, "entry is not an object", "needs_decision"})
				continue
			}
			name := str(m["name"])
			targetKey := "target_ip"
			if domain.key == "tunnels" {
				targetKey = "instance"
			}
			target := str(m[targetKey])
			addr, err := netip.ParseAddr(target)
			if name == "" || len(name) > 64 || err != nil || !addr.Is4() {
				*issues = append(*issues, Issue{field, "invalid name or IPv4 target", "needs_decision"})
				continue
			}
			mapping := workspace.Mapping{Name: name, Target: target}
			if domain.key == "tunnels" {
				mapping.Interface = str(m["if_name"])
				if !ifNamePattern.MatchString(mapping.Interface) {
					*issues = append(*issues, Issue{field, "invalid tunnel interface", "needs_decision"})
					continue
				}
				// A configured ISP is a label, never a measured egress.
				mapping.Label = str(m["egress_isp"])
			} else {
				vlan := str(m["vlan"])
				number, err := strconv.Atoi(vlan)
				if !vlanPattern.MatchString(vlan) || err != nil || number < 1 || number > 4094 {
					*issues = append(*issues, Issue{field, "invalid VLAN", "needs_decision"})
					continue
				}
				mapping.Interface = "Vlan" + strconv.Itoa(number)
			}
			domain.module.Mappings = append(domain.module.Mappings, mapping)
		}
	}
	return remote, business
}

func importSeeds(devices map[string]any, issues *[]Issue) []Seed {
	seeds := []Seed{}
	add := func(role string, v any, field string) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		address := str(m["ip"])
		if address == "" {
			return
		}
		if _, err := netip.ParseAddr(address); err != nil {
			*issues = append(*issues, Issue{field, "invalid device address", "needs_decision"})
			return
		}
		seeds = append(seeds, Seed{Role: role, Name: str(m["name"]), Address: address})
	}
	add("core", devices["core"], "devices.core")
	add("firewall", devices["firewall"], "devices.firewall")
	stageKey := "stage_switches"
	if _, present := devices["stage_switches"]; !present {
		// V1 normalize_config: legacy "switches" stands in for stage_switches.
		stageKey = "switches"
	}
	for _, group := range []struct{ key, role string }{{stageKey, "stage"}, {"access_switches", "access"}, {"servers", "server"}} {
		items, _ := devices[group.key].([]any)
		for i, item := range items {
			add(group.role, item, fmt.Sprintf("devices.%s[%d]", group.key, i))
		}
	}
	return seeds
}

func importDNS(raw []byte) ([]DNSTarget, error) {
	var state struct {
		Schema     int `json:"schema"`
		Generation int `json:"generation"`
		Rows       map[string]struct {
			Address    string  `json:"address"`
			Generation int     `json:"generation"`
			IP         *string `json:"ip"`
		} `json:"rows"`
		Segments []struct {
			ID              string   `json:"id"`
			Address         string   `json:"address"`
			IP              string   `json:"ip"`
			Generation      int      `json:"generation"`
			Start           float64  `json:"start"`
			End             *float64 `json:"end"`
			SampleNotBefore *float64 `json:"sampleNotBefore"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("DNS state is not valid JSON")
	}
	if state.Schema != 1 || state.Generation < 0 {
		return nil, fmt.Errorf("unsupported DNS state schema")
	}
	byID := map[string]*DNSTarget{}
	seen := map[int]bool{}
	for _, seg := range state.Segments {
		if seg.Generation < 1 || seg.Generation > state.Generation || seen[seg.Generation] {
			return nil, fmt.Errorf("DNS generation %d is invalid or duplicated", seg.Generation)
		}
		if addr, err := netip.ParseAddr(seg.IP); err != nil || !addr.Is4() {
			return nil, fmt.Errorf("DNS generation %d has an invalid IP", seg.Generation)
		}
		if seg.End != nil && *seg.End < seg.Start {
			return nil, fmt.Errorf("DNS generation %d ends before it starts", seg.Generation)
		}
		seen[seg.Generation] = true
		t := byID[seg.ID]
		if t == nil {
			t = &DNSTarget{ID: seg.ID, Address: seg.Address, Generations: []DNSGeneration{}}
			byID[seg.ID] = t
		}
		if t.Address != seg.Address {
			return nil, fmt.Errorf("DNS target %s changes address across generations", seg.ID)
		}
		t.Generations = append(t.Generations, DNSGeneration{seg.Generation, seg.IP, seg.Start, seg.End, seg.SampleNotBefore})
	}
	for id, row := range state.Rows {
		t := byID[id]
		if t == nil {
			t = &DNSTarget{ID: id, Address: row.Address, Generations: []DNSGeneration{}}
			byID[id] = t
		}
		if row.Generation > 0 {
			g := row.Generation
			t.CurrentGeneration = &g
		}
	}
	out := make([]DNSTarget, 0, len(byID))
	for _, t := range byID {
		sort.Slice(t.Generations, func(i, j int) bool { return t.Generations[i].Generation < t.Generations[j].Generation })
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Apply creates candidate Workspace id from plan in one transaction: the
// Workspace, its first configuration revision, DNS history and the import
// report. Any failure leaves nothing behind. (CLI; see ApplyCandidate for
// the isolated, disabled candidate of the V2.0-C cut-over flow.)
func Apply(ctx context.Context, store *storage.Store, id, name, actor string, plan Plan, now time.Time) (string, error) {
	runID := runIDOf(id, now)
	err := store.Write(ctx, func(tx *sql.Tx) error {
		if err := workspace.CreateTx(ctx, tx, id, name, plan.Settings, "v1-import", actor, now); err != nil {
			return err
		}
		return writeImportTx(ctx, tx, id, runID, plan, now)
	})
	return runID, err
}

// ApplyCandidate creates the plan as an isolated candidate Workspace
// (V2.0-C C7): disabled at generation 1, so nothing runs, publishes or
// writes target files until an Admin reviews it (configuration diff and
// pre-flight) and enables it. No V1 file is read beyond the given inputs or
// modified; the production cut-over itself belongs to V2.0-E.
func ApplyCandidate(ctx context.Context, svc *workspace.Service, g workspace.Guard, id, name string, plan Plan, now time.Time) (workspace.Workspace, string, error) {
	runID := runIDOf(id, now)
	settings := plan.Settings
	ws, err := svc.CreateDisabled(ctx, g, workspace.CreateRequest{ID: id, Name: name, Settings: &settings, Source: "v1-import",
		Description: "V1 import candidate", Metadata: map[string]string{"import_run": runID, "source": "v1"},
		Within: func(ctx context.Context, tx *sql.Tx) error { return writeImportTx(ctx, tx, id, runID, plan, now) }}, now)
	return ws, runID, err
}

func runIDOf(id string, now time.Time) string { return "imp_" + digest([]byte(id + now.String()))[:16] }

func writeImportTx(ctx context.Context, tx *sql.Tx, id, runID string, plan Plan, now time.Time) error {
	report, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	inputs, _ := json.Marshal(plan.Inputs)
	// V1 DNS history is history only: generations still open in V1 are
	// closed at the import time (the V1 resolver no longer answers for
	// this Workspace), no endpoint authorization window is created from
	// them, and new V2 generations are numbered after the highest imported
	// one (dns_generation_unique).
	nowEp := float64(now.UnixNano()) / 1e9
	maxGen := 0
	for _, t := range plan.DNSTargets {
		if _, err := tx.ExecContext(ctx, `INSERT INTO dns_targets (workspace_id, id, address, current_generation) VALUES (?, ?, ?, ?)`,
			id, t.ID, t.Address, t.CurrentGeneration); err != nil {
			return err
		}
		for _, g := range t.Generations {
			end := g.End
			if end == nil {
				e := math.Max(g.Start, nowEp)
				end = &e
			}
			if g.Generation > maxGen {
				maxGen = g.Generation
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO dns_generations (workspace_id, target_id, generation, ip, started_at, ended_at, sample_not_before)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, id, t.ID, g.Generation, g.IP, g.Start, end, g.SampleNotBefore); err != nil {
				return err
			}
		}
	}
	// V1 custom Ping targets are imported disabled: enabling one is a new,
	// explicit probe authorization (its endpoint window opens then).
	ts := timefmt.Format(now)
	for _, t := range plan.Conversion.CustomTargets {
		cidrs, _ := json.Marshal(t.PrivateCIDRs)
		if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_targets (workspace_id, id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, 1, 1, ?, ?)`, id, t.ID, t.Name, t.Group, t.Kind, t.Address, string(cidrs), ts, ts); err != nil {
			return err
		}
	}
	if len(plan.Conversion.CustomTargets) > 0 || maxGen > 0 {
		rev := 0
		if len(plan.Conversion.CustomTargets) > 0 {
			rev = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_meta (workspace_id, revision, last_generation) VALUES (?, ?, ?)`, id, rev, maxGen); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO import_runs (workspace_id, id, source, inputs, report, created_at) VALUES (?, ?, 'v1', ?, ?, ?)`,
		id, runID, string(inputs), string(report), timefmt.Format(now))
	return err
}

// ReasonImportReviewRequired refuses enabling a V1 import candidate whose
// import draft (the converted Schema 2 aggregate) has not been applied.
const ReasonImportReviewRequired = "import_review_required"

// Review states of the latest import run (detail "review" of
// import_review_required).
const (
	ReviewDraftMissing = "draft_missing" // no import draft linked (creation failed, CLI import)
	ReviewNotApplied   = "not_applied"   // the import draft has not been applied
)

// latestRunSQL selects the id of the Workspace's latest import run.
const latestRunSQL = `SELECT id FROM import_runs WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT 1`

// LatestPlanTx returns the latest import run of ws and its stored plan
// (the import report is the plan; V1 credentials were never part of it).
func LatestPlanTx(ctx context.Context, tx *sql.Tx, ws string) (string, Plan, error) {
	var id, report string
	err := tx.QueryRowContext(ctx, `SELECT id, report FROM import_runs WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT 1`, ws).Scan(&id, &report)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Plan{}, apperr.Reasoned(apperr.CodeNotFound, "import_not_found", "the Workspace has no V1 import", nil)
	}
	if err != nil {
		return "", Plan{}, err
	}
	var p Plan
	if err := json.Unmarshal([]byte(report), &p); err != nil {
		return "", Plan{}, apperr.Wrap(apperr.CodeIntegrity, "stored import report is invalid", err)
	}
	return id, p, nil
}

// LinkDraftTx records draftID as the import draft of run (replacing an
// earlier one and its operation): only applying this draft releases the
// enable gate.
func LinkDraftTx(ctx context.Context, tx *sql.Tx, ws, run, draftID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE import_runs SET report=json_remove(json_set(report, '$.review.draft_id', ?), '$.review.operation_id')
		WHERE workspace_id=? AND id=?`, draftID, ws, run)
	return err
}

// BindApplyTx records, in the Apply transaction, that operation op applies
// the latest import run's draft draftID. Any other draft is not an import
// review and changes nothing.
func BindApplyTx(ctx context.Context, tx *sql.Tx, ws, draftID, op string) error {
	_, err := tx.ExecContext(ctx, `UPDATE import_runs SET report=json_set(report, '$.review.operation_id', ?)
		WHERE workspace_id=? AND id=(`+latestRunSQL+`) AND json_extract(report, '$.review.draft_id')=?`, op, ws, ws, draftID)
	return err
}

// EnableGateTx is the lifecycle in-transaction hook of V1 import
// candidates (C-R04): enabling is refused until the latest import run's
// own import draft — the converted Schema 2 aggregate, with its critical
// rows completed so its pre-flight passed — has been applied (operation
// Applied). Neither an unrelated Apply nor a conversion without critical
// rows releases it: otherwise the candidate would run without the imported
// configuration. A failed or recovered import Apply keeps it closed; the
// import draft is then recreated from the stored plan.
func EnableGateTx(ctx context.Context, tx *sql.Tx, ws, to string) error {
	if to != "active" {
		return nil
	}
	var blocking int
	var draftID, opID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT ifnull(json_extract(report, '$.conversion.blocking'), 0), json_extract(report, '$.review.draft_id'),
		json_extract(report, '$.review.operation_id') FROM import_runs WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT 1`, ws).Scan(&blocking, &draftID, &opID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	refuse := func(review string) error {
		return apperr.Reasoned(apperr.CodeConflict, ReasonImportReviewRequired,
			"the V1 import draft has not been applied: review it, pass pre-flight and apply it first", map[string]any{"blocking": blocking, "review": review})
	}
	if !draftID.Valid || draftID.String == "" {
		return refuse(ReviewDraftMissing)
	}
	if !opID.Valid {
		return refuse(ReviewNotApplied)
	}
	var state string
	err = tx.QueryRowContext(ctx, `SELECT state FROM config_operations WHERE workspace_id=? AND id=? AND kind='apply'`, ws, opID.String).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(ReviewNotApplied)
	}
	if err != nil {
		return err
	}
	if state != "applied" {
		return refuse("operation_" + state)
	}
	// The applied revision must still carry the conversion (ReviewGaps):
	// an import draft emptied of its converted configuration is not a
	// review, even though its pre-flight would refuse it first.
	var body string
	err = tx.QueryRowContext(ctx, `SELECT c.body FROM config_operations o JOIN workspace_config c ON c.workspace_id=o.workspace_id AND c.revision=o.to_revision
		WHERE o.workspace_id=? AND o.id=?`, ws, opID.String).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(ReviewNotApplied)
	}
	if err != nil {
		return err
	}
	_, plan, err := LatestPlanTx(ctx, tx, ws)
	if err != nil {
		return err
	}
	if missing, _ := ReviewGaps(plan.Conversion, []byte(body)); len(missing) > 0 {
		return apperr.Reasoned(apperr.CodeConflict, ReasonImportReviewRequired,
			"the applied V1 import draft no longer carries the converted configuration", map[string]any{"blocking": blocking, "review": ReviewConversionMissing, "missing": missing})
	}
	return nil
}
