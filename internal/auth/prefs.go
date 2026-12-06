package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Languages are the supported UI languages (FRONTEND-CONTRACT 4.4).
var Languages = map[string]bool{"zh-CN": true, "en-US": true}

// Preferences are a user's persisted UI choices (V2.0-C C11). An empty
// Language means the user never chose: the client initialises from the
// browser language. CurrentWorkspace is re-authorised on every read.
type Preferences struct {
	Language         string `json:"language,omitempty"`
	CurrentWorkspace string `json:"current_workspace,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
}

// PreferencesUpdate changes the given fields only.
type PreferencesUpdate struct {
	Language         *string `json:"language,omitempty"`
	CurrentWorkspace *string `json:"current_workspace,omitempty"`
}

// Preferences returns p's preferences. A stored current Workspace p may no
// longer read (revoked, deleted) is not returned.
func (s *Service) Preferences(ctx context.Context, p Principal) (Preferences, error) {
	if p.Kind != "user" {
		return Preferences{}, apperr.New(apperr.CodeForbidden, "not allowed")
	}
	var out Preferences
	var lang, cur sql.NullString
	err := s.store.Reader().QueryRowContext(ctx, `SELECT language, current_workspace, updated_at FROM principal_preferences WHERE principal_id=?`, p.ID).
		Scan(&lang, &cur, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Preferences{}, nil
	}
	if err != nil {
		return Preferences{}, err
	}
	out.Language = lang.String
	if cur.Valid && p.HasWorkspace(cur.String) && s.workspaceVisible(ctx, cur.String) {
		out.CurrentWorkspace = cur.String
	}
	return out, nil
}

func (s *Service) workspaceVisible(ctx context.Context, ws string) bool {
	var state string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT state FROM workspace_lifecycle WHERE workspace_id=?`, ws).Scan(&state)
	return err == nil && state != "deleted"
}

// SetPreferences stores p's preferences. Only users have preferences; a
// kiosk's language is the big screen's own setting.
func (s *Service) SetPreferences(ctx context.Context, p Principal, u PreferencesUpdate) (Preferences, error) {
	if p.Kind != "user" {
		return Preferences{}, apperr.New(apperr.CodeForbidden, "not allowed")
	}
	if u.Language != nil && *u.Language != "" && !Languages[*u.Language] {
		return Preferences{}, apperr.Reasoned(apperr.CodeBadRequest, "unsupported_language", "language must be zh-CN or en-US", map[string]any{"language": *u.Language})
	}
	if u.CurrentWorkspace != nil && *u.CurrentWorkspace != "" {
		if !p.HasWorkspace(*u.CurrentWorkspace) || !s.workspaceVisible(ctx, *u.CurrentWorkspace) {
			return Preferences{}, apperr.New(apperr.CodeNotFound, "workspace not found")
		}
	}
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		ok, err := s.sessionValid(ctx, tx, p)
		if err != nil {
			return err
		}
		if !ok {
			return apperr.New(apperr.CodeUnauthenticated, "session expired or revoked")
		}
		var lang, cur any
		if u.Language != nil {
			if *u.Language != "" {
				lang = *u.Language
			}
		}
		if u.CurrentWorkspace != nil && *u.CurrentWorkspace != "" {
			cur = *u.CurrentWorkspace
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO principal_preferences (principal_id, language, current_workspace, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (principal_id) DO UPDATE SET
				language = CASE WHEN ? THEN excluded.language ELSE principal_preferences.language END,
				current_workspace = CASE WHEN ? THEN excluded.current_workspace ELSE principal_preferences.current_workspace END,
				updated_at = excluded.updated_at`,
			p.ID, lang, cur, timefmt.Format(s.now()), u.Language != nil, u.CurrentWorkspace != nil)
		return err
	})
	if err != nil {
		return Preferences{}, err
	}
	return s.Preferences(ctx, p)
}
