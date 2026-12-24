package graph

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// MarshalProperties converts a property map to a JSON string for storage.
// A nil or empty map returns "{}".
func MarshalProperties(props map[string]any) (string, error) {
	if len(props) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(props)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// UnmarshalProperties parses a JSON object string into a property map.
// An empty string or "{}" returns an empty map.
func UnmarshalProperties(raw string) (map[string]any, error) {
	if raw == "" || raw == "{}" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

// escapeGJSONPath converts a dot-separated property path into a gjson path
// where each segment is escaped so keys containing gjson metacharacters
// (*, ?, #, @, |, \, !, etc.) are matched literally.
func escapeGJSONPath(path string) string {
	if path == "" || strings.HasPrefix(path, "..") {
		return ""
	}
	if !strings.Contains(path, ".") {
		return gjson.Escape(path)
	}
	var b strings.Builder
	rem := path
	for {
		seg, rest, more := strings.Cut(rem, ".")
		esc := gjson.Escape(seg)
		if b.Len() == 0 {
			if esc != seg {
				b.Grow(len(path) + 4)
				b.WriteString(path[:len(path)-len(rem)])
				b.WriteString(esc)
			}
		} else {
			b.WriteByte('.')
			b.WriteString(esc)
		}
		if !more {
			if b.Len() == 0 {
				return path
			}
			return b.String()
		}
		rem = rest
	}
}

type propPathSpec struct {
	full      string
	gjsonPath string
}

func makePropSpecs(paths []string) []propPathSpec {
	specs := make([]propPathSpec, len(paths))
	for i, path := range paths {
		specs[i] = propPathSpec{full: path, gjsonPath: escapeGJSONPath(path)}
	}
	return specs
}

type jsonTokenKind uint8

const (
	tokMissing jsonTokenKind = iota
	tokNull
	tokBool
	tokNumber
	tokString
	tokOther
)

// jsonToken is a stack-allocated extracted JSON scalar used by WhereJSON to
// evaluate predicates across thousands of nodes without boxing values into any.
type jsonToken struct {
	kind jsonTokenKind
	str  string
	num  float64
	b    bool
}

// extractJSONToken reads a single pre-escaped gjson path into a stack jsonToken.
func extractJSONToken(raw, gjsonPath string) jsonToken {
	if raw == "" || raw == "{}" || gjsonPath == "" {
		return jsonToken{}
	}
	res := gjson.Get(raw, gjsonPath)
	if !res.Exists() {
		return jsonToken{}
	}
	switch res.Type {
	case gjson.Null:
		return jsonToken{kind: tokNull}
	case gjson.False:
		return jsonToken{kind: tokBool, b: false}
	case gjson.True:
		return jsonToken{kind: tokBool, b: true}
	case gjson.Number:
		return jsonToken{kind: tokNumber, num: res.Num}
	case gjson.String:
		return jsonToken{kind: tokString, str: res.Str}
	case gjson.JSON:
		return jsonToken{kind: tokOther, str: res.Raw}
	default:
		return jsonToken{}
	}
}

// extractJSONPaths reads multiple pre-escaped property paths from raw without
// decoding unrelated fields.
func extractJSONPaths(raw string, specs []propPathSpec, dst map[string]any) {
	if raw == "" || raw == "{}" || len(specs) == 0 {
		return
	}
	for i := range specs {
		sp := &specs[i]
		if sp.gjsonPath == "" {
			continue
		}
		res := gjson.Get(raw, sp.gjsonPath)
		if res.Exists() {
			dst[sp.full] = res.Value()
		}
	}
}
