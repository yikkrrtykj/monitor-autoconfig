// Package wsconfig is the unified Workspace configuration aggregate
// (V2.0-C C2): one versioned document per Workspace revision covering every
// configuration domain, its strict decoding, secret handling, field-level
// redacted diff and side-effect-free pre-flight.
//
// Version terms are kept apart:
//   - SchemaVersion: the aggregate document format (this package);
//   - Config Revision: workspace_config.revision, monotonic per Workspace;
//   - Lifecycle Generation: workspace_lifecycle.generation (C1);
//   - Runtime Applied Revision: what each runtime module verified (C4);
//   - Operation ID: one apply/recovery task (C4).
package wsconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
)

// SchemaVersion is the aggregate document version. Schema 1 bodies (V2.0-A
// Settings) are upgraded on read; nothing is rewritten in place.
const SchemaVersion = 2

// MaxBytes bounds an encoded aggregate.
const MaxBytes = 1 << 20

// Module is a Workspace feature switch with its mappings (Remote OB tunnel
// and Business VLAN display; schema 1 compatible).
type Module struct {
	Enabled  bool      `json:"enabled"`
	Mappings []Mapping `json:"mappings"`
	// Source records whether the state came from a V1 import, a V2 default
	// or an operator.
	Source string `json:"source"`
}

// Mapping is one configured interface mapping.
type Mapping struct {
	Name      string `json:"name"`
	Target    string `json:"target"`
	Interface string `json:"interface"`
	Label     string `json:"label,omitempty"`
}

// Status is disabled, unconfigured (enabled without mappings) or configured.
func (m Module) Status() string {
	switch {
	case !m.Enabled:
		return "disabled"
	case len(m.Mappings) == 0:
		return "unconfigured"
	}
	return "configured"
}

// Basics are the descriptive settings.
type Basics struct {
	EventName string `json:"event_name"`
	// Timezone is an IANA zone used for display only; stored times stay UTC
	// and are independent of the UI language.
	Timezone string `json:"timezone,omitempty"`
}

// Bigscreen is the tournament big screen configuration. Its Language is
// the screen's own setting, never an operator's.
type Bigscreen struct {
	Layout      string  `json:"layout"`
	StageGroups [][]int `json:"stage_groups"`
	Language    string  `json:"language"`
}

// Integration is an optional external platform (LibreNMS, Unpoller).
type Integration struct {
	Enabled  bool            `json:"enabled"`
	URL      string          `json:"url,omitempty"`
	Username string          `json:"username,omitempty"`
	Token    json.RawMessage `json:"token,omitempty"`
	Password json.RawMessage `json:"password,omitempty"`
}

// Integrations groups the optional platforms. Grafana (V2.0-E E5) is a
// read-only external link for engineers: only Enabled and URL are used and
// credentials are refused; V2 never writes to Grafana.
type Integrations struct {
	LibreNMS Integration `json:"librenms"`
	Unpoller Integration `json:"unpoller"`
	// Grafana is optional so that aggregates without it keep their
	// canonical form (and digest).
	Grafana *Integration `json:"grafana,omitempty"`
}

// Notification is the Workspace's Feishu channel and alert rules (V2.0-E
// E3). Webhook (bot token or an allowed https URL) and SignSecret are
// secrets ({"$secret": ...}). Alerts are evaluated and recorded whether or
// not the channel is enabled; Enabled only controls delivery.
type Notification struct {
	Enabled    bool            `json:"enabled"`
	Webhook    json.RawMessage `json:"webhook,omitempty"`
	SignSecret json.RawMessage `json:"sign_secret,omitempty"`
	Mentions   []string        `json:"mentions,omitempty"`
	// Language of the cards: zh-CN (default) or en-US.
	Language string `json:"language,omitempty"`
	// Categories evaluated (nil: infra, ap_icmp, ap_controller; player
	// Ping is opt-in and never part of infrastructure health).
	Categories []string `json:"categories,omitempty"`
	// SustainSeconds / RecoverSeconds (0: 60 s each; 10-3600).
	SustainSeconds int `json:"sustain_seconds,omitempty"`
	RecoverSeconds int `json:"recover_seconds,omitempty"`
}

// Notifications groups the saved channels.
type Notifications struct {
	Feishu Notification `json:"feishu"`
}

// DHCPSource is the Workspace's DHCP server for the read-only pool view
// (V1 /dhcp; V2.0-D F01/R08). Kind "" disables it; Password and
// EnablePassword are secrets ({"$secret": ...}).
type DHCPSource struct {
	Kind                string          `json:"kind"`
	Address             string          `json:"address,omitempty"`
	Port                int             `json:"port,omitempty"`
	URL                 string          `json:"url,omitempty"`
	Username            string          `json:"username,omitempty"`
	Password            json.RawMessage `json:"password,omitempty"`
	EnablePassword      json.RawMessage `json:"enable_password,omitempty"`
	SSHHostKey          string          `json:"ssh_host_key,omitempty"`
	SSHLegacyAlgorithms bool            `json:"ssh_legacy_algorithms,omitempty"`
	RefreshSeconds      int             `json:"refresh_seconds,omitempty"`
}

// Diagnostics are the operator diagnostics of a Workspace (V1 /dhcp and
// iPerf3). They run only on request; an Apply reloads nothing.
type Diagnostics struct {
	DHCP  DHCPSource     `json:"dhcp"`
	IPerf iperf.Settings `json:"iperf"`
}

// Aggregate is the whole configuration of one Workspace revision.
//
// Collection, Infra and Monitor carry the per-Workspace sections of the
// existing runtime formats (collect.WorkspaceFile without workspace_id,
// infra.WorkspaceFile without workspace_id, ping.WorkspaceFile including
// players and topology) and are validated by those runtimes' own
// validators: the aggregate never re-implements their rules. A nil section
// is not managed by the aggregate.
type Aggregate struct {
	SchemaVersion int             `json:"schema_version"`
	Basics        Basics          `json:"basics"`
	Collection    json.RawMessage `json:"collection,omitempty"`
	Infra         json.RawMessage `json:"infra,omitempty"`
	Monitor       json.RawMessage `json:"monitor,omitempty"`
	RemoteOB      Module          `json:"remote_ob"`
	BusinessVLAN  Module          `json:"business_vlan"`
	Bigscreen     Bigscreen       `json:"bigscreen"`
	Integrations  Integrations    `json:"integrations"`
	Notifications Notifications   `json:"notifications"`
	Diagnostics   Diagnostics     `json:"diagnostics"`
}

// Sections lists the top-level sections in diff and impact order.
var Sections = []string{"basics", "collection", "infra", "monitor", "remote_ob", "business_vlan", "bigscreen", "integrations", "notifications", "diagnostics"}

// Default is the configuration of a new (not imported) Workspace: Remote
// OB and Business VLAN off, no managed runtime sections, AP target
// publication off (it lives in infra.wireless and defaults false).
func Default() Aggregate {
	return Aggregate{
		SchemaVersion: SchemaVersion,
		RemoteOB:      Module{Enabled: false, Mappings: []Mapping{}, Source: "v2-default"},
		BusinessVLAN:  Module{Enabled: false, Mappings: []Mapping{}, Source: "v2-default"},
		Bigscreen:     Bigscreen{StageGroups: [][]int{}, Language: "zh-CN"},
	}
}

// legacySettings is the schema 1 body (V2.0-A workspace.Settings).
type legacySettings struct {
	EventName    string  `json:"event_name"`
	StageLayout  string  `json:"stage_layout"`
	StageGroups  [][]int `json:"stage_groups"`
	RemoteOB     Module  `json:"remote_ob"`
	BusinessVLAN Module  `json:"business_vlan"`
}

// Decode reads a stored body of the given schema version. Schema 1 is
// upgraded losslessly (existing Remote OB / Business VLAN switches and
// mappings keep their values and source).
func Decode(schema int, body []byte) (Aggregate, error) {
	switch schema {
	case 1:
		var s legacySettings
		if err := json.Unmarshal(body, &s); err != nil {
			return Aggregate{}, err
		}
		a := Default()
		a.Basics.EventName = s.EventName
		a.Bigscreen.Layout = s.StageLayout
		if s.StageGroups != nil {
			a.Bigscreen.StageGroups = s.StageGroups
		}
		a.RemoteOB, a.BusinessVLAN = normalizeModule(s.RemoteOB), normalizeModule(s.BusinessVLAN)
		return a, nil
	case SchemaVersion:
		return DecodeStrict(body)
	}
	return Aggregate{}, fmt.Errorf("unsupported configuration schema %d", schema)
}

func normalizeModule(m Module) Module {
	if m.Mappings == nil {
		m.Mappings = []Mapping{}
	}
	if m.Source == "" {
		m.Source = "v2-default"
	}
	return m
}

// DecodeStrict decodes a schema 2 document rejecting unknown fields and
// trailing data.
func DecodeStrict(body []byte) (Aggregate, error) {
	if len(body) > MaxBytes {
		return Aggregate{}, errors.New("configuration exceeds 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var a Aggregate
	if err := dec.Decode(&a); err != nil {
		return Aggregate{}, err
	}
	if dec.More() {
		return Aggregate{}, errors.New("trailing data")
	}
	if a.SchemaVersion != SchemaVersion {
		return Aggregate{}, fmt.Errorf("schema_version must be %d", SchemaVersion)
	}
	a.RemoteOB, a.BusinessVLAN = normalizeModule(a.RemoteOB), normalizeModule(a.BusinessVLAN)
	if a.Bigscreen.StageGroups == nil {
		a.Bigscreen.StageGroups = [][]int{}
	}
	return a, nil
}

// Encode returns the canonical encoding (sorted keys, compact): the same
// aggregate always encodes to the same bytes, so its digest is stable.
func Encode(a Aggregate) ([]byte, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	return canonical(raw)
}

// canonical re-encodes JSON with sorted object keys.
func canonical(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(sortTree(v))
}

func sortTree(v any) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(orderedMap, 0, len(keys))
		for _, k := range keys {
			out = append(out, kv{k, sortTree(x[k])})
		}
		return out
	case []any:
		for i := range x {
			x[i] = sortTree(x[i])
		}
	}
	return v
}

type kv struct {
	k string
	v any
}

type orderedMap []kv

func (m orderedMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(e.k)
		b.Write(k)
		b.WriteByte(':')
		v, err := json.Marshal(e.v)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// Digest is the SHA-256 of the canonical encoding.
func Digest(a Aggregate) (string, error) {
	raw, err := Encode(a)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// tree decodes an aggregate into a generic JSON tree (numbers kept exact).
func tree(a Aggregate) (map[string]any, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	return m, dec.Decode(&m)
}

func fromTree(m map[string]any) (Aggregate, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return Aggregate{}, err
	}
	return DecodeStrict(raw)
}
