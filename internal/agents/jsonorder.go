package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// jval is an order-preserving JSON value. Scalars and object keys keep their
// original bytes, so an unchanged document renders back identically when it
// was indented the way renderJSON indents (JSON.stringify(v, null, n) style).
type jval struct {
	kind    byte // '{', '[' or 0 for a scalar
	keys    []string
	rawKeys [][]byte
	vals    []*jval
	raw     []byte
}

func str(s string) *jval {
	var b bytes.Buffer
	writeJSString(&b, s)
	return &jval{raw: b.Bytes()}
}

// obj builds an object from alternating key, value pairs.
func obj(kv ...any) *jval {
	o := &jval{kind: '{'}
	for i := 0; i+1 < len(kv); i += 2 {
		o.set(kv[i].(string), kv[i+1].(*jval))
	}
	return o
}

func arrOf(vs ...*jval) *jval { return &jval{kind: '[', vals: vs} }

func (v *jval) index(key string) int {
	if v == nil || v.kind != '{' {
		return -1
	}
	for i, k := range v.keys {
		if k == key {
			return i
		}
	}
	return -1
}

func (v *jval) get(key string) *jval {
	if i := v.index(key); i >= 0 {
		return v.vals[i]
	}
	return nil
}

func (v *jval) set(key string, val *jval) {
	if i := v.index(key); i >= 0 {
		v.vals[i] = val
		return
	}
	var b bytes.Buffer
	writeJSString(&b, key)
	v.keys = append(v.keys, key)
	v.rawKeys = append(v.rawKeys, b.Bytes())
	v.vals = append(v.vals, val)
}

func (v *jval) del(i int) {
	if i < 0 || i >= len(v.keys) {
		return
	}
	v.keys = append(v.keys[:i], v.keys[i+1:]...)
	v.rawKeys = append(v.rawKeys[:i], v.rawKeys[i+1:]...)
	v.vals = append(v.vals[:i], v.vals[i+1:]...)
}

// objField returns the object at key, creating it at the end when missing.
func (v *jval) objField(key string) (*jval, error) { return v.field(key, '{') }

// arrField returns the array at key, creating it at the end when missing.
func (v *jval) arrField(key string) (*jval, error) { return v.field(key, '[') }

func (v *jval) field(key string, kind byte) (*jval, error) {
	if f := v.get(key); f != nil {
		if f.kind != kind {
			return nil, fmt.Errorf("%q has an unexpected JSON type", key)
		}
		return f, nil
	}
	f := &jval{kind: kind}
	v.set(key, f)
	return f, nil
}

// removeIf drops array elements matching pred and reports whether any were.
func (v *jval) removeIf(pred func(*jval) bool) bool {
	kept := v.vals[:0]
	for _, e := range v.vals {
		if !pred(e) {
			kept = append(kept, e)
		}
	}
	removed := len(kept) != len(v.vals)
	v.vals = kept
	return removed
}

// str returns the value of a string scalar, else "".
func (v *jval) str() string {
	if v == nil || v.kind != 0 {
		return ""
	}
	var s string
	if json.Unmarshal(v.raw, &s) != nil {
		return ""
	}
	return s
}

// parseJSON parses a complete JSON document into a jval.
func parseJSON(b []byte) (*jval, error) {
	if !json.Valid(b) {
		return nil, errors.New("invalid JSON")
	}
	p := &jparser{b: b}
	v := p.value()
	if p.err != nil {
		return nil, p.err
	}
	return v, nil
}

type jparser struct {
	b   []byte
	i   int
	err error
}

func (p *jparser) ws() {
	for p.i < len(p.b) && (p.b[p.i] == ' ' || p.b[p.i] == '\t' || p.b[p.i] == '\n' || p.b[p.i] == '\r') {
		p.i++
	}
}

func (p *jparser) value() *jval {
	p.ws()
	if p.err != nil || p.i >= len(p.b) {
		p.err = errors.New("unexpected end of JSON")
		return nil
	}
	switch p.b[p.i] {
	case '{':
		p.i++
		o := &jval{kind: '{'}
		for {
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == '}' {
				p.i++
				return o
			}
			raw := p.stringRaw()
			var k string
			_ = json.Unmarshal(raw, &k)
			p.ws()
			p.i++ // ':'
			val := p.value()
			if p.err != nil {
				return nil
			}
			o.keys, o.rawKeys, o.vals = append(o.keys, k), append(o.rawKeys, raw), append(o.vals, val)
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == ',' {
				p.i++
			}
		}
	case '[':
		p.i++
		a := &jval{kind: '['}
		for {
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == ']' {
				p.i++
				return a
			}
			val := p.value()
			if p.err != nil {
				return nil
			}
			a.vals = append(a.vals, val)
			p.ws()
			if p.i < len(p.b) && p.b[p.i] == ',' {
				p.i++
			}
		}
	case '"':
		return &jval{raw: p.stringRaw()}
	default:
		start := p.i
		for p.i < len(p.b) && !bytes.ContainsRune([]byte(" \t\r\n,]}"), rune(p.b[p.i])) {
			p.i++
		}
		return &jval{raw: p.b[start:p.i]}
	}
}

func (p *jparser) stringRaw() []byte {
	start := p.i
	p.i++ // opening quote
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case '\\':
			p.i += 2
		case '"':
			p.i++
			return p.b[start:p.i]
		default:
			p.i++
		}
	}
	p.err = errors.New("unterminated string")
	return nil
}

// renderJSON renders v indented like orig (indent unit taken from orig's
// first indented line, default two spaces), with a trailing newline when
// orig has one.
func renderJSON(v *jval, orig []byte) []byte {
	unit := []byte("  ")
	if i := bytes.IndexByte(orig, '\n'); i >= 0 {
		j := i + 1
		for j < len(orig) && (orig[j] == ' ' || orig[j] == '\t') {
			j++
		}
		if j > i+1 {
			unit = orig[i+1 : j]
		}
	}
	var b bytes.Buffer
	render(&b, v, unit, 0)
	if bytes.HasSuffix(orig, []byte("\n")) {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// renderCompact renders v without whitespace (for comparisons).
func renderCompact(v *jval) []byte {
	var b bytes.Buffer
	render(&b, v, nil, -1)
	return b.Bytes()
}

func render(b *bytes.Buffer, v *jval, unit []byte, level int) {
	nl := func(l int) {
		if level < 0 {
			return
		}
		b.WriteByte('\n')
		for range l {
			b.Write(unit)
		}
	}
	next := level + 1
	if level < 0 {
		next = -1
	}
	switch v.kind {
	case '{':
		if len(v.keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i := range v.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(level + 1)
			b.Write(v.rawKeys[i])
			b.WriteByte(':')
			if level >= 0 {
				b.WriteByte(' ')
			}
			render(b, v.vals[i], unit, next)
		}
		nl(level)
		b.WriteByte('}')
	case '[':
		if len(v.vals) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range v.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(level + 1)
			render(b, e, unit, next)
		}
		nl(level)
		b.WriteByte(']')
	default:
		b.Write(v.raw)
	}
}

// writeJSString writes s as JSON.stringify would: only quote, backslash and
// control characters are escaped; other characters are written as is.
func writeJSString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteString(strconv.FormatInt(int64(r)/16, 16))
				b.WriteString(strconv.FormatInt(int64(r)%16, 16))
				continue
			}
			if r == utf8.RuneError {
				b.WriteString(`\ufffd`)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}
