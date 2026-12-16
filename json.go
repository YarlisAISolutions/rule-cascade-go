package rulecascade

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Object is a JSON object that keeps its members in the order they were written.
//
// No result depends on the order of the members of an object, but a manifest or a bundle that comes
// out in the order it was written is easier to read and to compare, so every JSON object this
// package reads or returns is an *Object. The zero value is an empty object.
//
// A manifest is an *Object that a RuleSet keeps: Manifest and Bundle return it, not a copy. A
// change to it applies to the evaluations that follow; changing it while it is being evaluated is
// a data race in the caller. Documents and requests passed in are copied first, so changing them
// afterwards has no effect.
type Object struct {
	keys  []string
	vals  []any          // vals[i] is the value of keys[i]
	index map[string]int // position of each key, built only once an object has more than indexFrom members
}

// indexFrom is the size from which an object keeps a map from key to position. Below it a linear
// scan of the keys is faster than hashing, and most objects (expressions, rules, requests) are
// small, so they need no map at all.
const indexFrom = 16

// NewObject returns an empty object.
func NewObject() *Object { return &Object{} }

// pos returns the position of a member, or -1.
func (o *Object) pos(key string) int {
	if o == nil {
		return -1
	}
	if o.index != nil {
		if i, ok := o.index[key]; ok {
			return i
		}
		return -1
	}
	for i, k := range o.keys {
		if k == key {
			return i
		}
	}
	return -1
}

// value returns the value of a member, or nil.
func (o *Object) value(key string) any {
	if i := o.pos(key); i >= 0 {
		return o.vals[i]
	}
	return nil
}

// Len returns the number of members.
func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

// Keys returns the member names in order.
func (o *Object) Keys() []string {
	if o == nil {
		return nil
	}
	return append([]string(nil), o.keys...)
}

// Get returns the value of a member and whether it is present.
func (o *Object) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	if i := o.pos(key); i >= 0 {
		return o.vals[i], true
	}
	return nil, false
}

// Set adds a member, or replaces its value and keeps its position.
func (o *Object) Set(key string, value any) {
	if i := o.pos(key); i >= 0 {
		o.vals[i] = value
		return
	}
	o.keys = append(o.keys, key)
	o.vals = append(o.vals, value)
	switch n := len(o.keys); {
	case o.index != nil:
		o.index[key] = n - 1
	case n > indexFrom:
		o.reindex()
	}
}

func (o *Object) reindex() {
	o.index = make(map[string]int, len(o.keys))
	for i, k := range o.keys {
		o.index[k] = i
	}
}

// Delete removes a member.
func (o *Object) Delete(key string) {
	if o == nil {
		return
	}
	i := o.pos(key)
	if i < 0 {
		return
	}
	o.keys = append(o.keys[:i], o.keys[i+1:]...)
	o.vals = append(o.vals[:i], o.vals[i+1:]...)
	if o.index != nil {
		if len(o.keys) > indexFrom {
			o.reindex()
		} else {
			o.index = nil
		}
	}
}

// MarshalJSON writes the object with its members in order.
func (o *Object) MarshalJSON() ([]byte, error) { return Marshal(o) }

// UnmarshalJSON reads an object and keeps the order of its members.
func (o *Object) UnmarshalJSON(data []byte) error {
	v, err := ParseJSON(data)
	if err != nil {
		return err
	}
	parsed, ok := v.(*Object)
	if !ok {
		return errors.New("rulecascade: not a JSON object")
	}
	*o = *parsed
	return nil
}

// Nil-safe accessors used throughout the package. A missing member and a member of another type
// both give the zero value, which is what dict.get gives the reference implementation.

func (o *Object) get(key string) any {
	if o == nil {
		return nil
	}
	return o.value(key)
}

func (o *Object) has(key string) bool {
	_, ok := o.Get(key)
	return ok
}

func (o *Object) names() []string {
	if o == nil {
		return nil
	}
	return o.keys
}

func (o *Object) str(key string) string  { s, _ := o.get(key).(string); return s }
func (o *Object) obj(key string) *Object { return asObj(o.get(key)) }
func (o *Object) list(key string) []any  { l, _ := o.get(key).([]any); return l }
func (o *Object) copy() *Object          { c := NewObject(); c.update(o); return c }
func (o *Object) update(other *Object)   { other.each(o.Set) }
func (o *Object) each(fn func(string, any)) {
	if o == nil {
		return
	}
	for i, k := range o.keys {
		fn(k, o.vals[i])
	}
}

func asObj(v any) *Object { o, _ := v.(*Object); return o }

// ParseJSON reads one JSON value. Objects become *Object, arrays []any and numbers json.Number, so
// neither the order of members nor the text of a number is lost. The functions of this package
// that take such a value read each number as the IEEE 754 double nearest to its text.
//
// A lone surrogate escape (\ud800 without its partner, specification 4.1) is kept, as the three bytes
// UTF-8 would give that code unit, where encoding/json would put U+FFFD; evaluation and loading
// refuse such strings, and Marshal writes them back as the escape.
func ParseJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	p := &parser{dec: dec, data: data}
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

type parser struct {
	dec  *json.Decoder
	data []byte
}

// token is dec.Token, except that a string with a lone surrogate escape keeps it (see ParseJSON).
func (p *parser) token() (json.Token, error) {
	start := p.dec.InputOffset()
	tok, err := p.dec.Token()
	if s, ok := tok.(string); ok && err == nil {
		raw := p.data[start:p.dec.InputOffset()]
		if q := bytes.IndexByte(raw, '"'); q >= 0 && maySurrogate(raw[q:]) {
			return unquoteKeepingSurrogates(raw[q:], s), nil
		}
	}
	return tok, err
}

// maySurrogate reports whether a quoted string holds an escape from \ud800 to \udfff.
func maySurrogate(quoted []byte) bool {
	for i := 0; i+2 < len(quoted); i++ {
		if quoted[i] == '\\' && quoted[i+1] == 'u' && (quoted[i+2] == 'd' || quoted[i+2] == 'D') {
			return true
		}
	}
	return false
}

// unquoteKeepingSurrogates decodes a JSON string literal like encoding/json, except that a lone
// surrogate becomes the three bytes UTF-8 would give it. decoded is what encoding/json returned, the
// answer for a literal this cannot read.
func unquoteKeepingSurrogates(quoted []byte, decoded string) string {
	if len(quoted) < 2 || quoted[len(quoted)-1] != '"' {
		return decoded
	}
	in := quoted[1 : len(quoted)-1]
	hex4 := func(i int) (rune, bool) {
		if i+6 > len(in) || in[i] != '\\' || in[i+1] != 'u' {
			return 0, false
		}
		n, err := strconv.ParseUint(string(in[i+2:i+6]), 16, 32)
		return rune(n), err == nil
	}
	var b []byte
	for i := 0; i < len(in); {
		c := in[i]
		if c != '\\' {
			r, size := utf8.DecodeRune(in[i:])
			b = utf8.AppendRune(b, r) // invalid UTF-8 becomes U+FFFD, as with encoding/json
			i += size
			continue
		}
		if i+1 >= len(in) {
			return decoded
		}
		switch in[i+1] {
		case '"', '\\', '/':
			b = append(b, in[i+1])
		case 'b':
			b = append(b, '\b')
		case 'f':
			b = append(b, '\f')
		case 'n':
			b = append(b, '\n')
		case 'r':
			b = append(b, '\r')
		case 't':
			b = append(b, '\t')
		case 'u':
			r, ok := hex4(i)
			if !ok {
				return decoded
			}
			i += 6
			if r >= 0xD800 && r <= 0xDBFF {
				if low, ok := hex4(i); ok && low >= 0xDC00 && low <= 0xDFFF {
					b = utf8.AppendRune(b, utf16.DecodeRune(r, low))
					i += 6
					continue
				}
			}
			if r >= 0xD800 && r <= 0xDFFF {
				b = append(b, byte(0xE0|r>>12), byte(0x80|(r>>6)&0x3F), byte(0x80|r&0x3F))
			} else {
				b = utf8.AppendRune(b, r)
			}
			continue
		default:
			return decoded
		}
		i += 2
	}
	return string(b)
}

// surrogateAt returns the code unit of a lone surrogate kept at s[i] (see ParseJSON), or 0.
func surrogateAt(s string, i int) rune {
	if i+2 < len(s) && s[i] == 0xED && s[i+1] >= 0xA0 && s[i+1] <= 0xBF && s[i+2] >= 0x80 && s[i+2] <= 0xBF {
		return 0xD000 | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F)
	}
	return 0
}

// hasLoneSurrogate reports whether a string in value, or a member name, holds a lone surrogate
// (specification 4.1). In Go such a string holds the three bytes UTF-8 would give the code unit, as
// ParseJSON keeps it. It walks without recursion and visits each object once.
func hasLoneSurrogate(value any) bool {
	// Strings, keys included, are checked where they are found rather than pushed: putting a
	// string in an interface allocates, and this runs on every request.
	stack := make([]any, 1, 16)
	stack[0] = value
	var seen map[*Object]bool // made on the first object; most values hold one or a few
	for len(stack) > 0 {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch v := x.(type) {
		case string:
			if loneSurrogateIn(v) {
				return true
			}
		case *Object:
			if v == nil || seen[v] {
				continue
			}
			if seen == nil {
				seen = map[*Object]bool{}
			}
			seen[v] = true
			for i, k := range v.keys {
				if loneSurrogateIn(k) {
					return true
				}
				if s, ok := v.vals[i].(string); ok {
					if loneSurrogateIn(s) {
						return true
					}
					continue
				}
				stack = pushUnlessScalar(stack, v.vals[i])
			}
		case map[string]any:
			for k, m := range v {
				if loneSurrogateIn(k) {
					return true
				}
				stack = append(stack, m)
			}
		case []any:
			for _, m := range v {
				if s, ok := m.(string); ok {
					if loneSurrogateIn(s) {
						return true
					}
					continue
				}
				stack = append(stack, m)
			}
		case []string:
			for _, m := range v {
				if loneSurrogateIn(m) {
					return true
				}
			}
		}
	}
	return false
}

// pushUnlessScalar pushes a value that may hold strings further down.
func pushUnlessScalar(stack []any, v any) []any {
	switch v.(type) {
	case string, nil, bool, json.Number:
		return stack
	}
	return append(stack, v)
}

func loneSurrogateIn(s string) bool {
	for i := 0; i < len(s); i++ {
		if surrogateAt(s, i) != 0 {
			return true
		}
	}
	return false
}

func (p *parser) value() (any, error) {
	tok, err := p.token()
	if err == io.EOF {
		return nil, io.ErrUnexpectedEOF
	}
	if err != nil {
		return nil, err
	}
	switch tok {
	case json.Delim('{'):
		o := NewObject()
		for p.dec.More() {
			key, err := p.token()
			if err != nil {
				return nil, err
			}
			value, err := p.value()
			if err != nil {
				return nil, err
			}
			o.Set(key.(string), value)
		}
		_, err := p.dec.Token()
		return o, err
	case json.Delim('['):
		list := []any{}
		for p.dec.More() {
			value, err := p.value()
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err := p.dec.Token()
		return list, err
	}
	return tok, nil
}

// Marshal writes a JSON value compactly. Unlike encoding/json it keeps the member order of an
// *Object and escapes nothing in a string beyond what JSON requires.
func Marshal(v any) ([]byte, error) { return MarshalIndent(v, "") }

// MarshalIndent is Marshal with one member or element per line, each level indented by indent.
func MarshalIndent(v any, indent string) ([]byte, error) {
	n, err := normalize(v)
	if err != nil {
		return nil, err
	}
	return appendValue(nil, n, indent, 0), nil
}

func appendValue(b []byte, v any, indent string, depth int) []byte {
	newline := func(depth int) {
		if indent != "" {
			b = append(b, '\n')
			b = append(b, strings.Repeat(indent, depth)...)
		}
	}
	switch x := v.(type) {
	case nil:
		return append(b, "null"...)
	case bool:
		return strconv.AppendBool(b, x)
	case string:
		return appendString(b, x)
	case json.Number:
		return append(b, x...)
	case decimal:
		return append(b, x.String()...)
	case []any:
		if len(x) == 0 {
			return append(b, "[]"...)
		}
		b = append(b, '[')
		for i, item := range x {
			if i > 0 {
				b = append(b, ',')
			}
			newline(depth + 1)
			b = appendValue(b, item, indent, depth+1)
		}
		newline(depth)
		return append(b, ']')
	case *Object:
		if x.Len() == 0 {
			return append(b, "{}"...)
		}
		b = append(b, '{')
		for i, k := range x.keys {
			if i > 0 {
				b = append(b, ',')
			}
			newline(depth + 1)
			b = append(appendString(b, k), ':')
			if indent != "" {
				b = append(b, ' ')
			}
			b = appendValue(b, x.vals[i], indent, depth+1)
		}
		newline(depth)
		return append(b, '}')
	}
	panic(fmt.Sprintf("rulecascade: %T is not a JSON value", v))
}

const hexDigits = "0123456789abcdef"

// appendString writes a JSON string with the escapes of specification section 6 and no others:
// encoding/json would also escape <, >, & and U+2028/U+2029, which changes a checksum.
func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if r := surrogateAt(s, i); r != 0 { // a lone surrogate kept by ParseJSON goes back out as its escape
			b = append(b, s[start:i]...)
			b = append(b, '\\', 'u', hexDigits[r>>12], hexDigits[r>>8&0xf], hexDigits[r>>4&0xf], hexDigits[r&0xf])
			i += 2
			start = i + 1
			continue
		}
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		b = append(b, s[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\b':
			b = append(b, '\\', 'b')
		case '\f':
			b = append(b, '\\', 'f')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
		}
	}
	return append(append(b, s[start:]...), '"')
}

// jsonValuer is implemented by the result types, which know their own JSON form.
type jsonValuer interface{ jsonValue() *Object }

// normalize turns whatever a caller passes into the values this package works on: nil, bool,
// string, json.Number, []any and *Object. The result shares nothing with the argument.
//
// A map[string]any becomes an *Object with its keys sorted, and every number is read as the
// double nearest to it (see number).
func normalize(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, string:
		return x, nil
	case json.Number:
		return number(string(x))
	case float64:
		return floatNumber(x)
	case float32:
		return floatNumber(float64(x))
	case int:
		return number(strconv.Itoa(x))
	case int64:
		return number(strconv.FormatInt(x, 10))
	case int32:
		return number(strconv.FormatInt(int64(x), 10))
	case uint64:
		return number(strconv.FormatUint(x, 10))
	case []any:
		list := make([]any, len(x))
		for i, item := range x {
			n, err := normalize(item)
			if err != nil {
				return nil, err
			}
			list[i] = n
		}
		return list, nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		o := NewObject()
		for _, k := range keys {
			n, err := normalize(x[k])
			if err != nil {
				return nil, err
			}
			o.Set(k, n)
		}
		return o, nil
	case *Object:
		if x == nil {
			return nil, nil
		}
		o := &Object{keys: make([]string, 0, len(x.keys)), vals: make([]any, 0, len(x.keys))}
		for i, k := range x.keys {
			n, err := normalize(x.vals[i])
			if err != nil {
				return nil, err
			}
			o.Set(k, n)
		}
		return o, nil
	case jsonValuer:
		return normalize(x.jsonValue())
	}
	// anything else encoding/json can write: structs, typed maps and slices, other integer types
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("rulecascade: %T is not a JSON value: %w", v, err)
	}
	parsed, err := ParseJSON(data)
	if err != nil {
		return nil, err
	}
	return normalize(parsed)
}

// number reads a JSON number the way every mainstream parser does (specification section 4.2):
// it is the IEEE 754 double nearest to what was written, and the engine computes with the shortest
// decimal that identifies that double. So 9007199254740993 is 9007199254740992, a literal below
// the smallest double is zero, and a number too large for a double is not accepted.
//
// This is the one place where numbers enter the package: JSON text, YAML numbers read by the
// command and Go numbers handed to the library all pass through it.
func number(text string) (any, error) {
	if !validNumber(text) {
		return nil, fmt.Errorf("rulecascade: %q is not a JSON number", text)
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(f, 0) {
		return nil, fmt.Errorf("rulecascade: the number %.40s is outside the range of a double", text)
	}
	return json.Number(formatFloat(f)), nil
}

func floatNumber(f float64) (any, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, errors.New("rulecascade: NaN and infinity are not JSON numbers")
	}
	return json.Number(formatFloat(f)), nil
}

// formatFloat gives the shortest text that reads back as the same double.
func formatFloat(f float64) string {
	if f == 0 {
		return "0"
	}
	format := byte('f')
	if abs := math.Abs(f); abs < 1e-6 || abs >= 1e21 {
		format = 'e'
	}
	return strconv.FormatFloat(f, format, -1, 64)
}

// validNumber reports whether s follows the JSON number grammar.
func validNumber(s string) bool {
	digits := func() bool {
		n := 0
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s, n = s[1:], n+1
		}
		return n > 0
	}
	s = strings.TrimPrefix(s, "-")
	if strings.HasPrefix(s, "0") {
		s = s[1:]
	} else if !digits() {
		return false
	}
	if strings.HasPrefix(s, ".") {
		if s = s[1:]; !digits() {
			return false
		}
	}
	if len(s) > 0 && (s[0] == 'e' || s[0] == 'E') {
		s = s[1:]
		if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
			s = s[1:]
		}
		if !digits() {
			return false
		}
	}
	return s == ""
}

// clone copies a value of the internal model.
func clone(v any) any {
	switch x := v.(type) {
	case []any:
		list := make([]any, len(x))
		for i, item := range x {
			list[i] = clone(item)
		}
		return list
	case *Object:
		o := NewObject()
		x.each(func(k string, v any) { o.Set(k, clone(v)) })
		return o
	}
	return v
}
