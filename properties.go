package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// smallFloats holds pre-boxed float64 values for integers 0..255 so decoding
// small JSON numbers into map[string]any avoids heap-boxing allocations.
var smallFloats = func() [256]any {
	var a [256]any
	for i := range a {
		a[i] = float64(i)
	}
	return a
}()

// MarshalProperties converts a property map to a JSON string for storage.
// A nil or empty map returns "{}".
func MarshalProperties(props map[string]any) (string, error) {
	if len(props) == 0 {
		return "{}", nil
	}
	var stack [256]byte
	buf := append(stack[:0], '{')
	first := true
	for k, v := range props {
		if !first {
			buf = append(buf, ',')
		}
		first = false
		buf = appendJSONString(buf, k)
		buf = append(buf, ':')
		var err error
		buf, err = appendJSONValue(buf, v)
		if err != nil {
			return "", err
		}
	}
	buf = append(buf, '}')
	return string(buf), nil
}

func appendJSONValue(buf []byte, v any) ([]byte, error) {
	switch val := v.(type) {
	case nil:
		return append(buf, "null"...), nil
	case string:
		return appendJSONString(buf, val), nil
	case int:
		return strconv.AppendInt(buf, int64(val), 10), nil
	case int64:
		return strconv.AppendInt(buf, val, 10), nil
	case int32:
		return strconv.AppendInt(buf, int64(val), 10), nil
	case int16:
		return strconv.AppendInt(buf, int64(val), 10), nil
	case int8:
		return strconv.AppendInt(buf, int64(val), 10), nil
	case uint:
		return strconv.AppendUint(buf, uint64(val), 10), nil
	case uint64:
		return strconv.AppendUint(buf, val, 10), nil
	case uint32:
		return strconv.AppendUint(buf, uint64(val), 10), nil
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, fmt.Errorf("json: unsupported value: %v", val)
		}
		return strconv.AppendFloat(buf, val, 'g', -1, 64), nil
	case float32:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("json: unsupported value: %v", val)
		}
		return strconv.AppendFloat(buf, f, 'g', -1, 32), nil
	case bool:
		if val {
			return append(buf, "true"...), nil
		}
		return append(buf, "false"...), nil
	case []string:
		if val == nil {
			return append(buf, "null"...), nil
		}
		buf = append(buf, '[')
		for i, s := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendJSONString(buf, s)
		}
		return append(buf, ']'), nil
	case []int:
		if val == nil {
			return append(buf, "null"...), nil
		}
		buf = append(buf, '[')
		for i, n := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendInt(buf, int64(n), 10)
		}
		return append(buf, ']'), nil
	case []any:
		if val == nil {
			return append(buf, "null"...), nil
		}
		buf = append(buf, '[')
		for i, elem := range val {
			if i > 0 {
				buf = append(buf, ',')
			}
			var err error
			buf, err = appendJSONValue(buf, elem)
			if err != nil {
				return nil, err
			}
		}
		return append(buf, ']'), nil
	case map[string]any:
		if val == nil {
			return append(buf, "null"...), nil
		}
		buf = append(buf, '{')
		first := true
		for k, mv := range val {
			if !first {
				buf = append(buf, ',')
			}
			first = false
			buf = appendJSONString(buf, k)
			buf = append(buf, ':')
			var err error
			buf, err = appendJSONValue(buf, mv)
			if err != nil {
				return nil, err
			}
		}
		return append(buf, '}'), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return append(buf, b...), nil
	}
}

func appendJSONString(buf []byte, s string) []byte {
	buf = append(buf, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		buf = append(buf, s[start:i]...)
		switch c {
		case '"':
			buf = append(buf, '\\', '"')
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\t':
			buf = append(buf, '\\', 't')
		default:
			const hex = "0123456789abcdef"
			buf = append(buf, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
		start = i + 1
	}
	buf = append(buf, s[start:]...)
	return append(buf, '"')
}

// UnmarshalProperties parses a JSON object string into a property map.
// An empty string or "{}" returns an empty map.
func UnmarshalProperties(raw string) (map[string]any, error) {
	if raw == "" || raw == "{}" {
		return map[string]any{}, nil
	}
	p := jsonParser{s: raw}
	p.skipWS()
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return nil, errors.New("graph: invalid JSON object")
	}
	m, err := p.parseObject()
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.i != len(p.s) {
		return nil, errors.New("graph: trailing data after JSON object")
	}
	return m, nil
}

// jsonParser decodes JSON directly from an immutable string so unescaped keys
// and string values slice raw without copying or allocating.
type jsonParser struct {
	s string
	i int
}

func (p *jsonParser) skipWS() {
	for p.i < len(p.s) && p.s[p.i] <= ' ' {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *jsonParser) parseObject() (map[string]any, error) {
	p.i++ // skip '{'
	p.skipWS()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return map[string]any{}, nil
	}
	rem := len(p.s) - p.i
	est := 1
	if rem > 160 {
		est = 12
	} else if rem > 64 {
		est = 6
	} else if rem > 24 {
		est = 3
	}
	m := make(map[string]any, est)
	for {
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return nil, errors.New("graph: expected JSON object key")
		}
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, errors.New("graph: expected ':' in JSON object")
		}
		p.i++
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		m[key] = val
		p.skipWS()
		if p.i >= len(p.s) {
			return nil, errors.New("graph: unterminated JSON object")
		}
		switch p.s[p.i] {
		case ',':
			p.i++
		case '}':
			p.i++
			return m, nil
		default:
			return nil, errors.New("graph: expected ',' or '}' in JSON object")
		}
	}
}

func (p *jsonParser) parseArray() ([]any, error) {
	p.i++ // skip '['
	p.skipWS()
	if p.i < len(p.s) && p.s[p.i] == ']' {
		p.i++
		return []any{}, nil
	}
	arr := make([]any, 0, 4)
	for {
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		arr = append(arr, val)
		p.skipWS()
		if p.i >= len(p.s) {
			return nil, errors.New("graph: unterminated JSON array")
		}
		switch p.s[p.i] {
		case ',':
			p.i++
		case ']':
			p.i++
			return arr, nil
		default:
			return nil, errors.New("graph: expected ',' or ']' in JSON array")
		}
	}
}

func (p *jsonParser) parseValue() (any, error) {
	p.skipWS()
	if p.i >= len(p.s) {
		return nil, errors.New("graph: unexpected end of JSON")
	}
	switch p.s[p.i] {
	case '"':
		return p.parseString()
	case '{':
		return p.parseObject()
	case '[':
		return p.parseArray()
	case 't':
		if p.i+4 <= len(p.s) && p.s[p.i:p.i+4] == "true" {
			p.i += 4
			return true, nil
		}
		return nil, errors.New("graph: invalid JSON literal")
	case 'f':
		if p.i+5 <= len(p.s) && p.s[p.i:p.i+5] == "false" {
			p.i += 5
			return false, nil
		}
		return nil, errors.New("graph: invalid JSON literal")
	case 'n':
		if p.i+4 <= len(p.s) && p.s[p.i:p.i+4] == "null" {
			p.i += 4
			return nil, nil
		}
		return nil, errors.New("graph: invalid JSON literal")
	default:
		return p.parseNumberAny()
	}
}

func (p *jsonParser) parseString() (string, error) {
	p.i++ // skip '"'
	start := p.i
	s := p.s
	for i := start; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			p.i = i + 1
			return s[start:i], nil
		}
		if c == '\\' {
			p.i = i
			return p.parseEscapedString(start)
		}
	}
	return "", errors.New("graph: unterminated JSON string")
}

func (p *jsonParser) parseEscapedString(start int) (string, error) {
	buf := make([]byte, 0, len(p.s)-start)
	buf = append(buf, p.s[start:p.i]...)
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == '"' {
			p.i++
			return string(buf), nil
		}
		if c != '\\' {
			buf = append(buf, c)
			p.i++
			continue
		}
		p.i++
		if p.i >= len(p.s) {
			return "", errors.New("graph: unterminated escape")
		}
		esc := p.s[p.i]
		p.i++
		switch esc {
		case '"', '\\', '/':
			buf = append(buf, esc)
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'u':
			r, err := p.parseHex4()
			if err != nil {
				return "", err
			}
			if utf16.IsSurrogate(r) && p.i+6 <= len(p.s) && p.s[p.i] == '\\' && p.s[p.i+1] == 'u' {
				p.i += 2
				r2, err := p.parseHex4()
				if err != nil {
					return "", err
				}
				r = utf16.DecodeRune(r, r2)
			}
			buf = utf8.AppendRune(buf, r)
		default:
			return "", errors.New("graph: invalid JSON escape")
		}
	}
	return "", errors.New("graph: unterminated JSON string")
}

func (p *jsonParser) parseHex4() (rune, error) {
	if p.i+4 > len(p.s) {
		return 0, errors.New("graph: short \\u escape")
	}
	var r rune
	for j := range 4 {
		c := p.s[p.i+j]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, errors.New("graph: invalid hex in \\u escape")
		}
		r = (r << 4) | d
	}
	p.i += 4
	return r, nil
}

func (p *jsonParser) parseNumberAny() (any, error) {
	f, err := p.parseNumberFloat()
	if err != nil {
		return nil, err
	}
	if f >= 0 && f < float64(len(smallFloats)) && float64(int(f)) == f {
		return smallFloats[int(f)], nil
	}
	return f, nil
}

func (p *jsonParser) skipString() bool {
	s := p.s
	for i := p.i + 1; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			p.i = i + 1
			return true
		}
		if c == '\\' {
			i++
		}
	}
	return false
}

func (p *jsonParser) skipValue() bool {
	p.skipWS()
	if p.i >= len(p.s) {
		return false
	}
	switch p.s[p.i] {
	case '"':
		return p.skipString()
	case '{', '[':
		depth := 1
		p.i++
		for p.i < len(p.s) && depth > 0 {
			switch p.s[p.i] {
			case '"':
				if !p.skipString() {
					return false
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			p.i++
		}
		return depth == 0
	default:
		for p.i < len(p.s) {
			switch p.s[p.i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return true
			}
			p.i++
		}
		return true
	}
}

type propPathSpec struct {
	full   string
	head   string
	tail   string
	nested bool
}

func makePropSpecs(paths []string) []propPathSpec {
	specs := make([]propPathSpec, len(paths))
	for i, path := range paths {
		head, tail, nested := strings.Cut(path, ".")
		specs[i] = propPathSpec{full: path, head: head, tail: tail, nested: nested}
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

// extractJSONToken reads a single dot-separated path into a stack jsonToken.
func extractJSONToken(raw, path string) jsonToken {
	if raw == "" || raw == "{}" {
		return jsonToken{}
	}
	p := jsonParser{s: raw}
	return p.extractToken(path)
}

func (p *jsonParser) extractToken(path string) jsonToken {
	p.skipWS()
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return jsonToken{}
	}
	head, tail, nested := strings.Cut(path, ".")
	p.i++
	for {
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return jsonToken{}
		}
		key, err := p.parseString()
		if err != nil {
			return jsonToken{}
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return jsonToken{}
		}
		p.i++
		if key == head {
			if nested {
				return p.extractToken(tail)
			}
			return p.parseToken()
		}
		if !p.skipValue() {
			return jsonToken{}
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ',' {
			return jsonToken{}
		}
		p.i++
	}
}

func (p *jsonParser) parseToken() jsonToken {
	p.skipWS()
	if p.i >= len(p.s) {
		return jsonToken{}
	}
	switch p.s[p.i] {
	case '"':
		s, err := p.parseString()
		if err != nil {
			return jsonToken{}
		}
		return jsonToken{kind: tokString, str: s}
	case 't':
		if p.i+4 <= len(p.s) && p.s[p.i:p.i+4] == "true" {
			return jsonToken{kind: tokBool, b: true}
		}
		return jsonToken{}
	case 'f':
		if p.i+5 <= len(p.s) && p.s[p.i:p.i+5] == "false" {
			return jsonToken{kind: tokBool, b: false}
		}
		return jsonToken{}
	case 'n':
		if p.i+4 <= len(p.s) && p.s[p.i:p.i+4] == "null" {
			return jsonToken{kind: tokNull}
		}
		return jsonToken{}
	case '{', '[':
		start := p.i
		if !p.skipValue() {
			return jsonToken{}
		}
		return jsonToken{kind: tokOther, str: p.s[start:p.i]}
	default:
		f, err := p.parseNumberFloat()
		if err != nil {
			return jsonToken{}
		}
		return jsonToken{kind: tokNumber, num: f}
	}
}

func (p *jsonParser) parseNumberFloat() (float64, error) {
	start := p.i
	neg := false
	if p.s[p.i] == '-' {
		neg = true
		p.i++
	}
	if p.i >= len(p.s) || p.s[p.i] < '0' || p.s[p.i] > '9' {
		return 0, errors.New("graph: invalid JSON number")
	}
	var intVal int64
	digits := 0
	isInt := true
	if p.s[p.i] == '0' {
		p.i++
		digits = 1
	} else {
		for p.i < len(p.s) {
			c := p.s[p.i]
			if c < '0' || c > '9' {
				break
			}
			if digits < 15 {
				intVal = intVal*10 + int64(c-'0')
			} else {
				isInt = false
			}
			digits++
			p.i++
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == '.' || p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		isInt = false
		if p.s[p.i] == '.' {
			p.i++
			for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
				p.i++
			}
		}
		if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
			p.i++
			if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
				p.i++
			}
			for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
				p.i++
			}
		}
	}
	if isInt {
		if neg {
			return float64(-intVal), nil
		}
		return float64(intVal), nil
	}
	return strconv.ParseFloat(p.s[start:p.i], 64)
}

func (p *jsonParser) extractPath(path string) (any, bool) {
	p.skipWS()
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return nil, false
	}
	head, tail, nested := strings.Cut(path, ".")
	p.i++
	for {
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return nil, false
		}
		key, err := p.parseString()
		if err != nil {
			return nil, false
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, false
		}
		p.i++
		if key == head {
			if nested {
				return p.extractPath(tail)
			}
			v, err := p.parseValue()
			if err != nil {
				return nil, false
			}
			return v, true
		}
		if !p.skipValue() {
			return nil, false
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ',' {
			return nil, false
		}
		p.i++
	}
}

// extractJSONPaths reads multiple pre-split property paths from raw in one
// pass over top-level keys without decoding unrelated fields.
func extractJSONPaths(raw string, specs []propPathSpec, dst map[string]any) {
	if raw == "" || raw == "{}" || len(specs) == 0 {
		return
	}
	p := jsonParser{s: raw}
	p.skipWS()
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return
	}
	p.i++
	remaining := len(specs)
	for remaining > 0 {
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return
		}
		key, err := p.parseString()
		if err != nil {
			return
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return
		}
		p.i++

		matched := false
		valStart := p.i
		for i := range specs {
			sp := &specs[i]
			if sp.head != key {
				continue
			}
			if !sp.nested {
				v, err := p.parseValue()
				if err == nil {
					dst[sp.full] = v
				}
				matched = true
				remaining--
				break
			}
			sub := jsonParser{s: p.s, i: valStart}
			if v, found := sub.extractPath(sp.tail); found {
				dst[sp.full] = v
			}
			remaining--
		}
		if !matched {
			p.i = valStart
			if !p.skipValue() {
				return
			}
		}
		p.skipWS()
		if p.i >= len(p.s) || p.s[p.i] != ',' {
			return
		}
		p.i++
	}
}
