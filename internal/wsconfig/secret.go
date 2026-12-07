package wsconfig

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// SecretKey is the marker key of a secret value anywhere in the aggregate:
// {"$secret": {...}}. Stored secrets are AES-256-GCM sealed under a key
// derived from the instance keyring (SECURITY-CONTRACT: credentials are
// encrypted at rest, keys stored apart from the database). The plaintext
// never leaves the server: every API response carries only Redacted.
const SecretKey = "$secret"

// Sealed is the stored form of a secret.
type Sealed struct {
	KeyID string `json:"kid"`
	Nonce string `json:"n"`
	Data  string `json:"c"`
	// FP is an HMAC fingerprint of the plaintext (equality checks only).
	FP string `json:"fp"`
}

// Redacted is the only form an API response carries.
type Redacted struct {
	Set bool `json:"set"`
}

// SecretInput is a client's request for a secret field in a draft: keep
// the current value (the placeholder; never overwrites), set a new value,
// or clear it.
type SecretInput struct {
	Keep  bool    `json:"keep,omitempty"`
	Value *string `json:"value,omitempty"`
	Clear bool    `json:"clear,omitempty"`
}

// Sealer seals and opens secrets for one Workspace.
type Sealer interface {
	KeyID() string
	Key(kid, ws string) ([]byte, error)
}

// ErrNoSealer is returned when a secret must be sealed but no keyring is
// configured; secrets are never stored in plaintext.
var ErrNoSealer = errors.New("no secret key available")

func seal(s Sealer, ws, path, plaintext string) (Sealed, error) {
	if s == nil {
		return Sealed{}, ErrNoSealer
	}
	kid := s.KeyID()
	key, err := s.Key(kid, ws)
	if err != nil {
		return Sealed{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return Sealed{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Sealed{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return Sealed{}, err
	}
	ct := gcm.Seal(nil, nonce, []byte(plaintext), []byte(ws+"\x00"+path))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(path + "\x00" + plaintext))
	return Sealed{KeyID: kid, Nonce: base64.StdEncoding.EncodeToString(nonce), Data: base64.StdEncoding.EncodeToString(ct),
		FP: hex.EncodeToString(mac.Sum(nil))[:16]}, nil
}

// Open decrypts a sealed secret (server-side consumers only).
func Open(s Sealer, ws, path string, sealed Sealed) (string, error) {
	if s == nil {
		return "", ErrNoSealer
	}
	key, err := s.Key(sealed.KeyID, ws)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce, err := base64.StdEncoding.DecodeString(sealed.Nonce)
	if err != nil {
		return "", err
	}
	ct, err := base64.StdEncoding.DecodeString(sealed.Data)
	if err != nil {
		return "", err
	}
	pt, err := gcm.Open(nil, nonce, ct, []byte(ws+"\x00"+path))
	if err != nil {
		return "", errors.New("secret cannot be opened")
	}
	return string(pt), nil
}

// secretObject reports whether v is {"$secret": x} and returns x.
func secretObject(v any) (json.RawMessage, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return nil, false
	}
	x, ok := m[SecretKey]
	if !ok {
		return nil, false
	}
	raw, _ := json.Marshal(x)
	return raw, true
}

// OpenField opens the stored secret field at path (a JSON pointer such as
// /diagnostics/dhcp/password) of a sealed aggregate. An absent or empty
// field is not set (ok false); anything else that is not a sealed secret
// is an error, never used as plaintext.
func OpenField(s Sealer, ws, path string, raw json.RawMessage) (string, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false, nil
	}
	var w map[string]Sealed
	if err := json.Unmarshal(raw, &w); err != nil {
		return "", false, errors.New("secret field is not sealed")
	}
	sealed, ok := w[SecretKey]
	if !ok || len(w) != 1 || sealed.Data == "" {
		return "", false, errors.New("secret field is not sealed")
	}
	v, err := Open(s, ws, path, sealed)
	return v, err == nil, err
}
