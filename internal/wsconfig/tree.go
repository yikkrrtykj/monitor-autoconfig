package wsconfig

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
)

// Stable reasons of configuration errors (language neutral).
const (
	ReasonSecretKeepWithoutValue = "secret_keep_without_value"
	ReasonSecretInvalid          = "secret_input_invalid"
	ReasonSchemaInvalid          = "config_schema_invalid"
)

func escapeSeg(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// lookup returns the value at a JSON pointer in t.
func lookup(t any, ptr string) (any, bool) {
	if ptr == "" {
		return t, true
	}
	cur := t
	for _, seg := range strings.Split(ptr[1:], "/") {
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		switch x := cur.(type) {
		case map[string]any:
			v, ok := x[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(x) {
				return nil, false
			}
			cur = x[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// mapSecrets replaces every secret object in t (in place) with fn(path,
// inner) and returns the first error.
func mapSecrets(t any, path string, fn func(path string, inner json.RawMessage) (any, error)) (any, error) {
	if inner, ok := secretObject(t); ok {
		return fn(path, inner)
	}
	switch x := t.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, err := mapSecrets(x[k], path+"/"+escapeSeg(k), fn)
			if err != nil {
				return nil, err
			}
			if v == nil {
				delete(x, k)
			} else {
				x[k] = v
			}
		}
	case []any:
		for i := range x {
			v, err := mapSecrets(x[i], path+"/"+strconv.Itoa(i), fn)
			if err != nil {
				return nil, err
			}
			x[i] = v
		}
	}
	return t, nil
}

func secretWrap(v any) map[string]any { return map[string]any{SecretKey: v} }

// Redact returns a copy of a whose secrets show only whether they are set.
// It is the only form any API response or audit record carries.
func Redact(a Aggregate) (Aggregate, error) {
	t, err := tree(a)
	if err != nil {
		return Aggregate{}, err
	}
	out, err := mapSecrets(t, "", func(_ string, inner json.RawMessage) (any, error) {
		var s Sealed
		set := json.Unmarshal(inner, &s) == nil && s.Data != ""
		return secretWrap(Redacted{Set: set}), nil
	})
	if err != nil {
		return Aggregate{}, err
	}
	return fromTree(out.(map[string]any))
}

// RedactedJSON is Redact encoded canonically.
func RedactedJSON(a Aggregate) (json.RawMessage, error) {
	r, err := Redact(a)
	if err != nil {
		return nil, err
	}
	return Encode(r)
}

// ResolveSecrets turns a client's candidate (secret inputs: keep / value /
// clear, or the redacted {"set": ...} echoed back meaning keep) into a
// stored aggregate: kept secrets are copied from prior at the same path
// (a placeholder never overwrites a value), new values are sealed, cleared
// ones removed. A client can never inject sealed ciphertext.
func ResolveSecrets(candidate Aggregate, prior Aggregate, ws string, s Sealer) (Aggregate, error) {
	t, err := tree(candidate)
	if err != nil {
		return Aggregate{}, err
	}
	pt, err := tree(prior)
	if err != nil {
		return Aggregate{}, err
	}
	out, err := mapSecrets(t, "", func(path string, inner json.RawMessage) (any, error) {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(inner, &probe); err != nil {
			return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret input must be an object", map[string]any{"path": path})
		}
		for k := range probe {
			switch k {
			case "keep", "value", "clear", "set":
			default:
				return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret input accepts keep, value or clear", map[string]any{"path": path})
			}
		}
		var in SecretInput
		_ = json.Unmarshal(inner, &in)
		_, echoed := probe["set"]
		switch {
		case in.Value != nil && (in.Keep || in.Clear):
			return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret input must set exactly one of keep, value or clear", map[string]any{"path": path})
		case in.Value != nil:
			if *in.Value == "" || len(*in.Value) > 4096 {
				return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret value must be 1-4096 bytes", map[string]any{"path": path})
			}
			if v, ok := secretValidators[path]; ok {
				if err := v(*in.Value); err != nil {
					return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret value is not valid for this field", map[string]any{"path": path, "code": err.Error()})
				}
			}
			sealed, err := seal(s, ws, path, *in.Value)
			if err != nil {
				return nil, err
			}
			return secretWrap(sealed), nil
		case in.Clear:
			return nil, nil
		case in.Keep || echoed:
			prev, ok := lookup(pt, path)
			if inner, isSecret := secretObject(prev); ok && isSecret {
				var sealed Sealed
				if json.Unmarshal(inner, &sealed) == nil && sealed.Data != "" {
					return secretWrap(sealed), nil
				}
			}
			if echoed {
				var r Redacted
				if json.Unmarshal(inner, &r) == nil && !r.Set {
					return nil, nil
				}
			}
			return nil, apperr.Reasoned(apperr.CodeConflict, ReasonSecretKeepWithoutValue, "a kept secret has no current value", map[string]any{"path": path})
		}
		return nil, apperr.Reasoned(apperr.CodeBadRequest, ReasonSecretInvalid, "secret input must set keep, value or clear", map[string]any{"path": path})
	})
	if err != nil {
		return Aggregate{}, err
	}
	return fromTree(out.(map[string]any))
}

// SecretPaths lists the paths of the set secrets in a (sorted).
func SecretPaths(a Aggregate) ([]string, error) {
	t, err := tree(a)
	if err != nil {
		return nil, err
	}
	var out []string
	_, err = mapSecrets(t, "", func(path string, inner json.RawMessage) (any, error) {
		out = append(out, path)
		return secretWrap(json.RawMessage(inner)), nil
	})
	sort.Strings(out)
	return out, err
}
