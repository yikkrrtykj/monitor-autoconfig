// Package workspace manages Workspaces and their versioned configuration.
package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// ConfigSchemaVersion is the Workspace configuration body version.
const ConfigSchemaVersion = 1

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Workspace is one event workspace.
type Workspace struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Mode           string `json:"mode"`
	Status         string `json:"status"`
	ConfigRevision int    `json:"config_revision"`
	CreatedAt      string `json:"created_at"`
	// Lifecycle is the lifecycle state (C1) and Generation its counter;
	// both are separate from the config revision.
	Lifecycle  string `json:"lifecycle"`
	Generation int64  `json:"lifecycle_generation"`
}

// Mapping is one configured Remote OB tunnel or Business VLAN interface.
type Mapping struct {
	Name      string `json:"name"`
	Target    string `json:"target"`
	Interface string `json:"interface"`
	Label     string `json:"label,omitempty"`
}

// Module is a Workspace feature switch with its mappings.
type Module struct {
	Enabled  bool      `json:"enabled"`
	Mappings []Mapping `json:"mappings"`
	// Source records whether the state came from a V1 import or a V2 default.
	Source string `json:"source"`
}

// Status is Disabled, Unconfigured (enabled without mappings) or Configured.
func (m Module) Status() string {
	switch {
	case !m.Enabled:
		return "disabled"
	case len(m.Mappings) == 0:
		return "unconfigured"
	}
	return "configured"
}

// Settings is the typed configuration body.
type Settings struct {
	EventName    string  `json:"event_name"`
	StageLayout  string  `json:"stage_layout"`
	StageGroups  [][]int `json:"stage_groups"`
	RemoteOB     Module  `json:"remote_ob"`
	BusinessVLAN Module  `json:"business_vlan"`
	// BigscreenLanguage is the tournament screen's own UI language
	// (schema 2 bigscreen.language; zh-CN for schema 1), never an
	// operator's preference (V2.0-C C11).
	BigscreenLanguage string `json:"bigscreen_language,omitempty"`
}

// DefaultSettings are used for a new (not imported) Workspace: Remote OB is
// off by default (MIGRATION-ROLLBACK.md).
func DefaultSettings() Settings {
	return Settings{
		RemoteOB:     Module{Enabled: false, Mappings: []Mapping{}, Source: "v2-default"},
		BusinessVLAN: Module{Enabled: false, Mappings: []Mapping{}, Source: "v2-default"},
		StageGroups:  [][]int{},
	}
}

// Service is the Workspace repository.
type Service struct {
	store               *storage.Store
	hooks               lifecycleHooks
	Now                 func() time.Time
	ArchiveVerifyMaxAge time.Duration
}

// New returns a Workspace service.
func New(store *storage.Store) *Service { return &Service{store: store} }

func (s *Service) nowTime() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) verifyMaxAge() time.Duration {
	if s.ArchiveVerifyMaxAge > 0 {
		return s.ArchiveVerifyMaxAge
	}
	return 30 * 24 * time.Hour
}

func ts(t time.Time) string { return timefmt.Format(t) }

// Create makes a Workspace with an initial configuration revision.
func (s *Service) Create(ctx context.Context, id, name string, settings Settings, source, actor string, now time.Time) (Workspace, error) {
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		return CreateTx(ctx, tx, id, name, settings, source, actor, now)
	})
	if err != nil {
		return Workspace{}, err
	}
	return s.Get(ctx, id)
}

// CreateTx creates a Workspace and revision 1 inside an existing write
// transaction (used by imports that must be atomic with other rows).
func CreateTx(ctx context.Context, tx *sql.Tx, id, name string, settings Settings, source, actor string, now time.Time) error {
	if !idPattern.MatchString(id) {
		return apperr.New(apperr.CodeBadRequest, "workspace id must match [a-z0-9][a-z0-9-]{0,63}")
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return apperr.New(apperr.CodeBadRequest, "workspace name must be 1-128 characters")
	}
	if settings.StageGroups == nil {
		settings.StageGroups = [][]int{}
	}
	body, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces (id, name, mode, status, config_revision, created_at) VALUES (?, ?, 'live', 'active', 1, ?)`,
		id, name, ts(now)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "PRIMARY KEY") {
			return apperr.New(apperr.CodeConflict, "workspace already exists")
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_config (workspace_id, revision, schema_version, body, source, actor, created_at) VALUES (?, 1, ?, ?, ?, ?, ?)`,
		id, ConfigSchemaVersion, string(body), source, actor, ts(now)); err != nil {
		return err
	}
	_, err = storage.BumpState(ctx, tx, id, now)
	return err
}

// Get returns one Workspace.
func (s *Service) Get(ctx context.Context, id string) (Workspace, error) {
	s.store.Note("workspace.read")
	var w Workspace
	err := s.store.Reader().QueryRowContext(ctx, `SELECT w.id, w.name, w.mode, w.status, w.config_revision, w.created_at, l.state, l.generation FROM workspaces w JOIN workspace_lifecycle l ON l.workspace_id=w.id WHERE w.id=?`, id).
		Scan(&w.ID, &w.Name, &w.Mode, &w.Status, &w.ConfigRevision, &w.CreatedAt, &w.Lifecycle, &w.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	return w, err
}

// List returns all Workspaces except deleted ones, or only ids when ids is
// non-nil.
func (s *Service) List(ctx context.Context, ids map[string]bool) ([]Workspace, error) {
	return s.ListAll(ctx, ids, false)
}

// ListAll is List that can include deleted (tombstoned) Workspaces.
func (s *Service) ListAll(ctx context.Context, ids map[string]bool, deleted bool) ([]Workspace, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT w.id, w.name, w.mode, w.status, w.config_revision, w.created_at, l.state, l.generation
		FROM workspaces w JOIN workspace_lifecycle l ON l.workspace_id=w.id WHERE ? OR l.state <> 'deleted' ORDER BY w.id`, deleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workspace{}
	for rows.Next() {
		var w Workspace
		if err := rows.Scan(&w.ID, &w.Name, &w.Mode, &w.Status, &w.ConfigRevision, &w.CreatedAt, &w.Lifecycle, &w.Generation); err != nil {
			return nil, err
		}
		if ids == nil || ids[w.ID] {
			out = append(out, w)
		}
	}
	return out, rows.Err()
}

// Settings returns the active configuration and its revision.
func (s *Service) Settings(ctx context.Context, id string) (Settings, int, error) {
	var body string
	var revision, schema int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT c.body, c.revision, c.schema_version FROM workspace_config c JOIN workspaces w
		ON w.id=c.workspace_id AND w.config_revision=c.revision WHERE w.id=?`, id).Scan(&body, &revision, &schema)
	if errors.Is(err, sql.ErrNoRows) {
		return Settings{}, 0, apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	if err != nil {
		return Settings{}, 0, err
	}
	settings, err := DecodeSettings(schema, []byte(body))
	if err != nil {
		return Settings{}, 0, apperr.Wrap(apperr.CodeIntegrity, "stored workspace configuration is invalid", err)
	}
	return settings, revision, nil
}

// projectionV2 is the part of a schema 2 aggregate body (package wsconfig)
// that the Workspace view and the big-screen projection read.
type projectionV2 struct {
	Basics struct {
		EventName string `json:"event_name"`
	} `json:"basics"`
	Bigscreen struct {
		Layout      string  `json:"layout"`
		StageGroups [][]int `json:"stage_groups"`
		Language    string  `json:"language"`
	} `json:"bigscreen"`
	RemoteOB     Module `json:"remote_ob"`
	BusinessVLAN Module `json:"business_vlan"`
}

// DecodeSettings reads the descriptive settings of a stored configuration
// body of any supported schema (1: V2.0-A Settings; 2: the V2.0-C
// aggregate). Every configuration write goes through the V2.0-C
// transaction (package wsconfig); this package only reads.
func DecodeSettings(schema int, body []byte) (Settings, error) {
	switch schema {
	case 1:
		var s Settings
		err := json.Unmarshal(body, &s)
		s.BigscreenLanguage = "zh-CN"
		return s, err
	case 2:
		var p projectionV2
		if err := json.Unmarshal(body, &p); err != nil {
			return Settings{}, err
		}
		return Settings{EventName: p.Basics.EventName, StageLayout: p.Bigscreen.Layout, StageGroups: p.Bigscreen.StageGroups,
			RemoteOB: p.RemoteOB, BusinessVLAN: p.BusinessVLAN, BigscreenLanguage: p.Bigscreen.Language}, nil
	}
	return Settings{}, errors.New("unsupported configuration schema")
}
