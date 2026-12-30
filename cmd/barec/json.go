// JSON values that keep the order of an object's keys, written as Python's json.dumps writes them: the transcript and
// the state files are read by the model and compared byte for byte by the tests, so neither a map's order nor
// encoding/json's escapes will do. encoding/json still does the parsing.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A JSON value is one of: Null, bool, float64, string, []any, *Obj. A nil interface means "not there".
type jnull struct{}

// Null is JSON's null, apart from nil: a key that is absent.
var Null = jnull{}

type member struct {
	key string
	val any
}

// Obj is a JSON object in the order its keys were added.
type Obj struct {
	m []member
}

func newObj() *Obj {
	return &Obj{}
}

func (o *Obj) index(key string) int {
	if o == nil {
		return -1
	}
	for i := range o.m {
		if o.m[i].key == key {
			return i
		}
	}
	return -1
}

// get returns nil when the key is absent.
func (o *Obj) get(key string) any {
	if i := o.index(key); i >= 0 {
		return o.m[i].val
	}
	return nil
}

// set replaces the value keeping its position, or appends.
func (o *Obj) set(key string, v any) *Obj {
	if v == nil {
		v = Null
	}
	if i := o.index(key); i >= 0 {
		o.m[i].val = v
	} else {
		o.m = append(o.m, member{key, v})
	}
	return o
}

// del removes the key and returns what it held, or nil.
func (o *Obj) del(key string) any {
	i := o.index(key)
	if i < 0 {
		return nil
	}
	v := o.m[i].val
	o.m = append(o.m[:i], o.m[i+1:]...)
	return v
}

func isNull(v any) bool {
	_, ok := v.(jnull)
	return ok
}

func asObj(v any) *Obj {
	o, _ := v.(*Obj)
	return o
}

func isObj(v any) bool {
	_, ok := v.(*Obj)
	return ok
}

func isArr(v any) bool {
	_, ok := v.([]any)
	return ok
}

func isStr(v any) bool {
	_, ok := v.(string)
	return ok
}

func isNum(v any) bool {
	_, ok := v.(float64)
	return ok
}

// jobj is the member key of v, or nil when v is not an object or has none.
func jobj(v any, key string) any {
	return asObj(v).get(key)
}

// jstrOk is the member key of v when it is a string.
func jstrOk(v any, key string) (string, bool) {
	s, ok := jobj(v, key).(string)
	return s, ok
}

// jstr is the member key of v, or "" unless it is a string.
func jstr(v any, key string) string {
	s, _ := jobj(v, key).(string)
	return s
}

func jnum(v any, key string, fallback float64) float64 {
	if n, ok := jobj(v, key).(float64); ok {
		return n
	}
	return fallback
}

// jtruthy is Python's truthiness.
func jtruthy(v any) bool {
	switch x := v.(type) {
	case nil, jnull:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case *Obj:
		return len(x.m) > 0
	}
	return true
}

func jgetTruthy(v any, key string) bool {
	return jtruthy(jobj(v, key))
}

// jeach is the elements of an array or the values of an object, in order; nothing for anything else.
func jeach(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case *Obj:
		out := make([]any, len(x.m))
		for i := range x.m {
			out[i] = x.m[i].val
		}
		return out
	}
	return nil
}

func jdup(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = jdup(x[i])
		}
		return out
	case *Obj:
		out := &Obj{m: make([]member, len(x.m))}
		for i := range x.m {
			out.m[i] = member{x.m[i].key, jdup(x.m[i].val)}
		}
		return out
	}
	return v
}

// strOrNull is s, or Null when ok is false.
func strOrNull(s string, ok bool) any {
	if ok {
		return s
	}
	return Null
}

// ---- parsing ------------------------------------------------------------------------------------------------------

type jsonSyntax struct {
	pos int // the byte where the text stops being JSON
}

func (e *jsonSyntax) Error() string {
	return "invalid JSON"
}

func parseValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := newObj()
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := k.(string)
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				o.m = append(o.m, member{key, v})
			}
			_, err := dec.Token()
			return o, err
		case '[':
			a := []any{}
			for dec.More() {
				v, err := parseValue(dec)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err := dec.Token()
			return a, err
		}
		return nil, &json.SyntaxError{Offset: dec.InputOffset()}
	case json.Number:
		f, err := strconv.ParseFloat(string(t), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return nil, err
		}
		return f, nil
	case string:
		return t, nil
	case bool:
		return t, nil
	case nil:
		return Null, nil
	}
	return nil, &json.SyntaxError{Offset: dec.InputOffset()}
}

// jsonParse reads one JSON value. strict refuses anything but whitespace after it; otherwise what follows is left
// alone and *used gets the bytes the value took. A failure is a *jsonSyntax.
func jsonParseUsed(text string, strict bool, used *int) (any, error) {
	skip := 0
	if strings.HasPrefix(text, "\xEF\xBB\xBF") { // a byte order mark some editors write
		skip = 3
	}
	dec := json.NewDecoder(strings.NewReader(text[skip:]))
	dec.UseNumber()
	v, err := parseValue(dec)
	if err != nil {
		// The decoder's own offsets differ by the kind of token; the scanner's are always the bytes read up to and
		// with the one that cannot be there.
		pos := len(text)
		var syn *json.SyntaxError
		var discard any
		if bad := json.Unmarshal([]byte(text[skip:]), &discard); errors.As(bad, &syn) && syn.Offset > 0 {
			pos = min(skip+int(syn.Offset), len(text))
		}
		return nil, &jsonSyntax{pos}
	}
	end := skip + int(dec.InputOffset())
	if used != nil {
		*used = end
	}
	if strict {
		rest := strings.TrimLeft(text[end:], " \t\r\n")
		if rest != "" {
			return nil, &jsonSyntax{len(text) - len(rest)}
		}
	}
	return v, nil
}

// jsonStrict is the one value text holds, and nothing after it.
func jsonStrict(text string) (any, error) {
	return jsonParseUsed(text, true, nil)
}

// jsonLoose is the value text starts with, or nil.
func jsonLoose(text string) any {
	v, _ := jsonParseUsed(text, false, nil)
	return v
}

// jsonLocate turns a byte offset into a line, a column and a count of characters, all in characters, not bytes.
func jsonLocate(text string, at int) (line, col, chars int) {
	line, col = 1, 1
	for i := 0; i < at && i < len(text); i++ {
		if text[i]&0xC0 == 0x80 {
			continue
		}
		chars++
		col++
		if text[i] == '\n' {
			line++
			col = 1
		}
	}
	return
}

// jsonError says where text is not JSON; "" when it is. The model reads these messages (a tool call whose arguments
// do not parse, an edited transcript that does not load), so they say where the text went wrong.
func jsonError(text string) string {
	_, err := jsonStrict(text)
	if err == nil {
		return ""
	}
	var syn *jsonSyntax
	errors.As(err, &syn)
	line, col, chars := jsonLocate(text, syn.pos)
	return fmt.Sprintf("invalid JSON at line %d column %d (char %d)", line, col, chars)
}

// ---- writing ------------------------------------------------------------------------------------------------------

const (
	jfIndent = 1 // json.dumps(indent=1)
	jfTight  = 2 // separators (",", ":")
	jfASCII  = 4 // ensure_ascii=True
)

func dumpString(b *strings.Builder, s string, flags int) {
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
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
			if c < 0x20 {
				fmt.Fprintf(b, "\\u%04x", c)
			} else if c >= 0x80 && flags&jfASCII != 0 {
				cp, size := utf8.DecodeRuneInString(s[i:])
				if cp == utf8.RuneError && size <= 1 {
					cp = 0xFFFD
				} else {
					i += size - 1
				}
				if cp >= 0x10000 {
					cp -= 0x10000
					fmt.Fprintf(b, "\\u%04x\\u%04x", 0xD800+(cp>>10), 0xDC00+(cp&0x3FF))
				} else {
					fmt.Fprintf(b, "\\u%04x", cp)
				}
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

func dumpNumber(b *strings.Builder, d float64) {
	if math.IsNaN(d) || math.IsInf(d, 0) {
		b.WriteString("null")
	} else if d == math.Floor(d) && math.Abs(d) < 1e16 {
		b.WriteString(strconv.FormatInt(int64(d), 10))
	} else {
		text := ""
		for prec := 1; prec <= 17; prec++ { // the shortest that reads back as the same number
			text = strconv.FormatFloat(d, 'g', prec, 64)
			if back, err := strconv.ParseFloat(text, 64); err == nil && back == d {
				break
			}
		}
		b.WriteString(text)
	}
}

func dumpValue(b *strings.Builder, v any, flags, depth int) {
	switch x := v.(type) {
	case nil, jnull:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		dumpNumber(b, x)
	case string:
		dumpString(b, x, flags)
	case []any:
		dumpList(b, len(x), false, flags, depth, func(i int) { dumpValue(b, x[i], flags, depth+1) })
	case *Obj:
		dumpList(b, len(x.m), true, flags, depth, func(i int) {
			dumpString(b, x.m[i].key, flags)
			if flags&jfTight != 0 {
				b.WriteString(":")
			} else {
				b.WriteString(": ")
			}
			dumpValue(b, x.m[i].val, flags, depth+1)
		})
	default:
		b.WriteString("null")
	}
}

func dumpList(b *strings.Builder, n int, object bool, flags, depth int, item func(i int)) {
	open, closing := byte('['), byte(']')
	if object {
		open, closing = '{', '}'
	}
	b.WriteByte(open)
	if n == 0 {
		b.WriteByte(closing)
		return
	}
	for i := 0; i < n; i++ {
		if i > 0 {
			if flags&(jfIndent|jfTight) != 0 {
				b.WriteString(",")
			} else {
				b.WriteString(", ")
			}
		}
		if flags&jfIndent != 0 {
			b.WriteByte('\n')
			b.WriteString(strings.Repeat(" ", depth+1))
		}
		item(i)
	}
	if flags&jfIndent != 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Repeat(" ", depth))
	}
	b.WriteByte(closing)
}

func jsonDump(v any, flags int) string {
	var b strings.Builder
	dumpValue(&b, v, flags, 0)
	return b.String()
}

// jsonLoadFile is the value the file holds, or nil.
func jsonLoadFile(path string) any {
	raw, err := readFile(path)
	if err != nil {
		return nil
	}
	v, err := jsonStrict(string(raw))
	if err != nil {
		return nil
	}
	return v
}

// jsonSave writes v atomically, with a newline at its end.
func jsonSave(path string, v any, flags int) error {
	return writeFileAtomic(path, []byte(jsonDump(v, flags)+"\n"))
}
