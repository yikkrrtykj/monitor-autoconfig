// Package v1import reads V1 configuration and state read-only and converts
// them into a V2 import plan. It never writes V1 files.
package v1import

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"
)

// Python semantics used by the V1 parser that Go does not share by default.

// pyIsSpace matches Python str.isspace for one character.
func pyIsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x1c, 0x1d, 0x1e, 0x1f, 0x85:
		return true
	}
	return r > 0x7f && (unicode.Is(unicode.Zs, r) || r == 0x2028 || r == 0x2029)
}

func pyStrip(s string) string  { return strings.TrimFunc(s, pyIsSpace) }
func pyRStrip(s string) string { return strings.TrimRightFunc(s, pyIsSpace) }

// pySplitLines matches Python str.splitlines() (no keepends).
func pySplitLines(text string) []string {
	var lines []string
	start := 0
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, string(runes[start:i]))
			start = i + 1
		case '\r':
			lines = append(lines, string(runes[start:i]))
			if i+1 < len(runes) && runes[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(runes) {
		lines = append(lines, string(runes[start:]))
	}
	return lines
}

// pyDigits reports whether s is one or more Unicode decimal digits (Python
// re \d) and returns their ASCII form (Python int() accepts any Nd digit).
func pyDigits(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	var b strings.Builder
	for _, r := range s {
		if !unicode.Is(unicode.Nd, r) {
			return "", false
		}
		b.WriteByte(byte('0' + digitValue(r)))
	}
	return b.String(), true
}

// digitValue returns the value of a Unicode decimal digit. Nd code points
// come in contiguous runs whose length is a multiple of ten and whose first
// code point has value zero, so the value is the offset from the run start.
func digitValue(r rune) int {
	start := r
	for unicode.Is(unicode.Nd, start-1) {
		start--
	}
	return int(r-start) % 10
}

// ParseSimpleYAML is a faithful port of V1 platform_config.parse_simple_yaml,
// the only format V1 writes for event-config.yml. A JSON document is accepted
// as V1 does. Golden outputs produced by the V1 parser itself are checked in
// tests.
func ParseSimpleYAML(text string) (any, error) {
	if strings.HasPrefix(pyStrip(text), "{") {
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			return nil, err
		}
		return v, nil
	}
	type row struct {
		indent int
		text   string
	}
	var rows []row
	for _, raw := range pySplitLines(text) {
		clean := pyRStrip(stripComment(raw))
		if pyStrip(clean) == "" {
			continue
		}
		trimmed := strings.TrimLeft(clean, " ")
		rows = append(rows, row{len(clean) - len(trimmed), trimmed})
	}
	var parseBlock func(index, indent int) (any, int, error)
	parseBlock = func(index, indent int) (any, int, error) {
		if index >= len(rows) {
			return map[string]any{}, index, nil
		}
		if rows[index].indent == indent && strings.HasPrefix(rows[index].text, "- ") {
			result := []any{}
			for index < len(rows) {
				r := rows[index]
				if r.indent < indent || r.indent != indent || !strings.HasPrefix(r.text, "- ") {
					break
				}
				item := pyStrip(r.text[2:])
				index++
				switch {
				case item == "":
					value, next, err := parseBlock(index, indent+2)
					if err != nil {
						return nil, 0, err
					}
					result = append(result, value)
					index = next
				case strings.Contains(item, ":") && !strings.HasPrefix(item, "'") && !strings.HasPrefix(item, `"`):
					key, rawValue, _ := strings.Cut(item, ":")
					first, err := scalar(rawValue)
					if err != nil {
						return nil, 0, err
					}
					obj := map[string]any{pyStrip(key): first}
					for index < len(rows) && rows[index].indent > indent {
						child := rows[index]
						if child.indent < indent+2 || !strings.Contains(child.text, ":") {
							break
						}
						ckey, cvalue, _ := strings.Cut(child.text, ":")
						if pyStrip(cvalue) != "" {
							v, err := scalar(cvalue)
							if err != nil {
								return nil, 0, err
							}
							obj[pyStrip(ckey)] = v
							index++
						} else if index+1 < len(rows) && rows[index+1].indent > child.indent {
							v, next, err := parseBlock(index+1, child.indent+2)
							if err != nil {
								return nil, 0, err
							}
							obj[pyStrip(ckey)] = v
							index = next
						} else {
							obj[pyStrip(ckey)] = ""
							index++
						}
					}
					result = append(result, obj)
				default:
					v, err := scalar(item)
					if err != nil {
						return nil, 0, err
					}
					result = append(result, v)
				}
			}
			return result, index, nil
		}
		result := map[string]any{}
		for index < len(rows) {
			r := rows[index]
			if r.indent < indent || r.indent != indent {
				break
			}
			if !strings.Contains(r.text, ":") {
				return nil, 0, fmt.Errorf("invalid YAML line: %s", r.text)
			}
			key, rawValue, _ := strings.Cut(r.text, ":")
			key = pyStrip(key)
			if pyStrip(rawValue) != "" {
				v, err := scalar(rawValue)
				if err != nil {
					return nil, 0, err
				}
				result[key] = v
				index++
			} else if index+1 < len(rows) && rows[index+1].indent > r.indent {
				v, next, err := parseBlock(index+1, indent+2)
				if err != nil {
					return nil, 0, err
				}
				result[key] = v
				index = next
			} else {
				result[key] = ""
				index++
			}
		}
		return result, index, nil
	}
	start := 0
	if len(rows) > 0 {
		start = rows[0].indent
	}
	parsed, pos, err := parseBlock(0, start)
	if err != nil {
		return nil, err
	}
	if pos != len(rows) {
		return nil, fmt.Errorf("could not parse the complete YAML document")
	}
	return parsed, nil
}

func stripComment(line string) string {
	quote := rune(0)
	escaped := false
	for idx, char := range line {
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' {
			escaped = true
			continue
		}
		if char == '\'' || char == '"' {
			switch {
			case quote == char:
				quote = 0
			case quote == 0:
				quote = char
			}
			continue
		}
		if char == '#' && quote == 0 {
			return line[:idx]
		}
	}
	return line
}

// numberBody splits an optional leading minus sign from s.
func numberBody(value string) (string, string) {
	if strings.HasPrefix(value, "-") {
		return "-", value[1:]
	}
	return "", value
}

func scalar(value string) (any, error) {
	value = pyStrip(value)
	switch value {
	case "":
		return "", nil
	case "[]":
		return []any{}, nil
	case "{}":
		return map[string]any{}, nil
	}
	// Python: value[0:1] == value[-1:] and value[:1] in quotes (also true for
	// a single quote character).
	if (value[0] == '\'' || value[0] == '"') && value[0] == value[len(value)-1] {
		if value[0] == '"' {
			var s string
			if len(value) < 2 || json.Unmarshal([]byte(value), &s) != nil {
				return nil, fmt.Errorf("invalid quoted scalar: %s", value)
			}
			return s, nil
		}
		if len(value) < 2 {
			return "", nil
		}
		return strings.ReplaceAll(value[1:len(value)-1], "''", "'"), nil
	}
	switch strings.ToLower(value) {
	case "true", "yes", "on":
		return true, nil
	case "false", "no", "off":
		return false, nil
	case "null", "none", "~":
		return nil, nil
	}
	sign, body := numberBody(value)
	if digits, ok := pyDigits(body); ok {
		// Python ints are unbounded; keep the exact value as a JSON number.
		n, _ := new(big.Int).SetString(sign+digits, 10)
		return json.Number(n.String()), nil
	}
	if whole, frac, ok := strings.Cut(body, "."); ok {
		w, okW := pyDigits(whole)
		f, okF := pyDigits(frac)
		if okW && okF {
			x, err := strconv.ParseFloat(sign+w+"."+f, 64)
			if err != nil || math.IsInf(x, 0) {
				// Python yields inf, which JSON (and V2) cannot carry.
				return nil, fmt.Errorf("number out of range: %s", value)
			}
			return x, nil
		}
	}
	return value, nil
}
