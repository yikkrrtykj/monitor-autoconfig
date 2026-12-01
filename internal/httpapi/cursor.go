package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Pagination (F-07). Every list route takes limit (default 100, max 500) and
// an opaque cursor. A cursor is HMAC-signed and bound to the Workspace, the
// list and the filter it was issued for; a cursor that was tampered with, or
// replayed against another Workspace, list or filter, is rejected with 400.
// The key is generated per process, so cursors do not survive a restart
// (clients start again from the first page).
const maxCursorBytes = 1024

type cursorCodec struct{ key []byte }

func newCursorCodec(key []byte) cursorCodec {
	if len(key) == 0 {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic("cursor key: " + err.Error())
		}
	}
	return cursorCodec{key: key}
}

type cursorPayload struct {
	V      int    `json:"v"`
	WS     string `json:"w"`
	List   string `json:"l"`
	Filter string `json:"f"`
	After  string `json:"a"`
}

func (c cursorCodec) mac(raw []byte) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte("monitor-v2 cursor\x00"))
	m.Write(raw)
	return m.Sum(nil)[:16]
}

func (c cursorCodec) encode(ws, list, filter, after string) string {
	if after == "" {
		return ""
	}
	raw, _ := json.Marshal(cursorPayload{V: 1, WS: ws, List: list, Filter: filter, After: after})
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(c.mac(raw))
}

var errCursor = apperr.New(apperr.CodeBadRequest, "cursor is invalid, expired or does not belong to this list")

func (c cursorCodec) decode(cursor, ws, list, filter string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	if len(cursor) > maxCursorBytes {
		return "", errCursor
	}
	body, sig, ok := strings.Cut(cursor, ".")
	if !ok {
		return "", errCursor
	}
	raw, err1 := base64.RawURLEncoding.DecodeString(body)
	mac, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil || !hmac.Equal(mac, c.mac(raw)) {
		return "", errCursor
	}
	var p cursorPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.V != 1 || p.WS != ws || p.List != list || p.Filter != filter || p.After == "" {
		return "", errCursor
	}
	return p.After, nil
}

// pageRequest reads limit and cursor for list on ws with the given filter.
func (s *Server) pageRequest(r *http.Request, ws, list, filter string) (inventory.Page, error) {
	limit, err := intQuery(r, "limit", inventory.DefaultPageSize, 1, inventory.MaxPageSize)
	if err != nil {
		return inventory.Page{}, err
	}
	after, err := s.cursors.decode(r.URL.Query().Get("cursor"), ws, list, filter)
	if err != nil {
		return inventory.Page{}, err
	}
	return inventory.Page{After: after, Limit: limit}, nil
}
