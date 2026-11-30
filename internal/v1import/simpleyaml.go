// Package v1import reads V1 configuration and state read-only and converts
// them into a V2 import plan. It never writes V1 files.
package v1import

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ParseSimpleYAML is a faithful port of V1 platform_config.parse_simple_yaml,
// the only format V1 writes for event-config.yml. A JSON document is accepted
// as V1 does. Golden outputs produced by the V1 parser itself are checked in
// tests.
func ParseSimpleYAML(text string) (any, error) {
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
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
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		clean := strings.TrimRight(stripComment(raw), " \t\r")
		if strings.TrimSpace(clean) == "" {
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
				item := strings.TrimSpace(r.text[2:])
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
					obj := map[string]any{strings.TrimSpace(key): first}
					for index < len(rows) && rows[index].indent > indent {
						child := rows[index]
						if child.indent < indent+2 || !strings.Contains(child.text, ":") {
							break
						}
						ckey, cvalue, _ := strings.Cut(child.text, ":")
						if strings.TrimSpace(cvalue) != "" {
							v, err := scalar(cvalue)
							if err != nil {
								return nil, 0, err
							}
							obj[strings.TrimSpace(ckey)] = v
							index++
						} else if index+1 < len(rows) && rows[index+1].indent > child.indent {
							v, next, err := parseBlock(index+1, child.indent+2)
							if err != nil {
								return nil, 0, err
							}
							obj[strings.TrimSpace(ckey)] = v
							index = next
						} else {
							obj[strings.TrimSpace(ckey)] = ""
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
			key = strings.TrimSpace(key)
			if strings.TrimSpace(rawValue) != "" {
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

var (
	intPattern   = regexp.MustCompile(`^-?\d+$`)
	floatPattern = regexp.MustCompile(`^-?\d+\.\d+$`)
)

func scalar(value string) (any, error) {
	value = strings.TrimSpace(value)
	switch value {
	case "":
		return "", nil
	case "[]":
		return []any{}, nil
	case "{}":
		return map[string]any{}, nil
	}
	if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '\'' || value[0] == '"') {
		if value[0] == '"' {
			var s string
			if err := json.Unmarshal([]byte(value), &s); err != nil {
				return nil, fmt.Errorf("invalid quoted scalar: %s", value)
			}
			return s, nil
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
	if intPattern.MatchString(value) {
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return n, nil
		}
		return value, nil
	}
	if floatPattern.MatchString(value) {
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			return f, nil
		}
	}
	return value, nil
}
