package v1import

import (
	"encoding/json"
	"sort"
	"strings"
)

// Import review completeness (C final exit). The import draft stays
// editable — the Admin revises the converted configuration — but applying
// it only counts as the import review when it still carries what the
// conversion produced:
//
//   - every Schema 2 section the conversion filled (collection, infra,
//     monitor) is present, and
//   - every critical row with a target has that target present (resolved:
//     the Admin completed or kept it).
//
// Critical rows without a target (a V1 value V2 could not convert, e.g. an
// address conflict) cannot be resolved inside the draft; they are reported
// to the pre-flight as review items, which the persisted pre-flight bound
// to the Apply records. Nothing is dropped silently.

// Review reasons.
const (
	// ReasonImportConversionMissing: a converted section or a critical
	// target is absent from the reviewed configuration.
	ReasonImportConversionMissing = "import_conversion_missing"
	// ReasonImportCriticalReview: a critical V1 value had no V2 target and
	// needs the Admin's review outside the draft.
	ReasonImportCriticalReview = "import_critical_review"
	// ReviewConversionMissing is the enable-gate review state for an
	// applied import draft that lost converted configuration.
	ReviewConversionMissing = "conversion_missing"
)

// ReviewGaps compares a configuration document (the aggregate JSON) with
// the conversion: missing are JSON pointers (sections or critical targets)
// the document no longer has; review are the sources of critical rows
// without a target. Both are sorted and de-duplicated.
func ReviewGaps(conv Conversion, body []byte) (missing, review []string) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return []string{"/"}, nil
	}
	miss := map[string]bool{}
	for name, raw := range map[string]json.RawMessage{"collection": conv.Collection, "infra": conv.Infra, "monitor": conv.Monitor} {
		if len(raw) > 0 && string(raw) != "null" && !present(doc, "/"+name) {
			miss["/"+name] = true
		}
	}
	rev := map[string]bool{}
	for _, f := range conv.Fields {
		if !f.Critical {
			continue
		}
		if f.Target == "" {
			rev[f.Source] = true
			continue
		}
		if !present(doc, f.Target) {
			miss[f.Target] = true
		}
	}
	return keys(miss), keys(rev)
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// present reports whether the JSON pointer p resolves to a non-null value.
func present(doc any, p string) bool {
	cur := doc
	for _, tok := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if tok == "" {
			continue
		}
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		if cur, ok = m[tok]; !ok {
			return false
		}
	}
	return cur != nil
}
