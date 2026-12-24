package exam

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// The graders are a port of the TypeScript graders of the ITDrills website,
// which read kubectl's JSON output with JavaScript semantics: optional
// chaining, strict equality, truthiness. V reproduces exactly these
// semantics, so the rules can be written line by line like the original and
// both implementations grade the same (see the fixtures in testdata).

// V is a decoded JSON value or JavaScript's undefined (the zero value).
type V struct {
	v       any
	defined bool
}

// undefined is JavaScript's undefined.
var undefined = V{}

// of wraps a value decoded by encoding/json.
func of(v any) V { return V{v: v, defined: true} }

// parseJSON is json() of the original: undefined if the command failed or
// did not print JSON.
func parseJSON(r *Result) V {
	if r == nil || r.Code != 0 {
		return undefined
	}
	var v any
	if err := json.Unmarshal([]byte(r.Stdout), &v); err != nil {
		return undefined
	}
	return of(v)
}

// G follows a path of object keys like a?.b?.c; anything missing is undefined.
func (x V) G(keys ...string) V {
	for _, k := range keys {
		m, ok := x.v.(map[string]any)
		if !ok || !x.defined {
			return undefined
		}
		v, ok := m[k]
		if !ok {
			return undefined
		}
		x = of(v)
	}
	return x
}

// I is a?.[i] for arrays.
func (x V) I(i int) V {
	a, ok := x.v.([]any)
	if !x.defined || !ok || i < 0 || i >= len(a) {
		return undefined
	}
	return of(a[i])
}

// Undef reports x === undefined.
func (x V) Undef() bool { return !x.defined }

// Null reports x === null.
func (x V) Null() bool { return x.defined && x.v == nil }

// Nullish reports x == null (undefined or null).
func (x V) Nullish() bool { return !x.defined || x.v == nil }

// Arr returns the elements of an array; anything else gives none, like ?? [].
func (x V) Arr() []V {
	a, ok := x.v.([]any)
	if !x.defined || !ok {
		return nil
	}
	out := make([]V, len(a))
	for i, e := range a {
		out[i] = of(e)
	}
	return out
}

// IsArr reports Array.isArray(x).
func (x V) IsArr() bool { _, ok := x.v.([]any); return x.defined && ok }

// Obj returns the entries of an object (Object.entries(x ?? {})).
func (x V) Obj() map[string]V {
	m, ok := x.v.(map[string]any)
	if !x.defined || !ok {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, e := range m {
		out[k] = of(e)
	}
	return out
}

// Len is x?.length for arrays and strings; ok is false if it is undefined.
func (x V) Len() (int, bool) {
	switch t := x.v.(type) {
	case []any:
		return len(t), x.defined
	case string:
		return len([]rune(t)), x.defined
	}
	return 0, false
}

// LenIs reports x?.length === n.
func (x V) LenIs(n int) bool {
	l, ok := x.Len()
	return ok && l == n
}

// Str returns the string if x is one.
func (x V) Str() (string, bool) {
	s, ok := x.v.(string)
	return s, x.defined && ok
}

// Num returns the number if x is one.
func (x V) Num() (float64, bool) {
	f, ok := x.v.(float64)
	return f, x.defined && ok
}

// Is reports x === s for a string.
func (x V) Is(s string) bool {
	v, ok := x.Str()
	return ok && v == s
}

// IsNum reports x === n for a number.
func (x V) IsNum(n float64) bool {
	v, ok := x.Num()
	return ok && v == n
}

// IsTrue reports x === true.
func (x V) IsTrue() bool { b, ok := x.v.(bool); return x.defined && ok && b }

// IsFalse reports x === false.
func (x V) IsFalse() bool { b, ok := x.v.(bool); return x.defined && ok && !b }

// Truthy is JavaScript's truthiness.
func (x V) Truthy() bool {
	if !x.defined {
		return false
	}
	switch t := x.v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// Or is x ?? d.
func (x V) Or(d V) V {
	if x.Nullish() {
		return d
	}
	return x
}

// strictEq is a === b for JSON values (objects and arrays are never equal,
// as they are different references).
func strictEq(a, b V) bool {
	if !a.defined || !b.defined {
		return a.defined == b.defined
	}
	switch x := a.v.(type) {
	case nil:
		return b.v == nil
	case bool:
		y, ok := b.v.(bool)
		return ok && x == y
	case float64:
		y, ok := b.v.(float64)
		return ok && x == y
	case string:
		y, ok := b.v.(string)
		return ok && x == y
	}
	return false
}

// String is String(x) of JavaScript for JSON values.
func (x V) String() string {
	if !x.defined {
		return "undefined"
	}
	switch t := x.v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return jsNumber(t)
	case string:
		return t
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if e != nil {
				parts[i] = of(e).String()
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// Stringify is JSON.stringify(x); undefined gives "undefined" (only used
// in comparisons and substring checks, where that never matches).
func (x V) Stringify() string {
	if !x.defined {
		return "undefined"
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(x.v); err != nil {
		return "undefined"
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func jsNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// joinJS is [...].join(sep): null and undefined become empty strings.
func joinJS(parts []V, sep string) string {
	s := make([]string, len(parts))
	for i, p := range parts {
		if !p.Nullish() {
			s[i] = p.String()
		}
	}
	return strings.Join(s, sep)
}

// parseIntJS is parseInt(s, 10): leading digits after optional white space
// and sign, NaN if there are none.
func parseIntJS(s string) float64 {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	sign := 1.0
	if s != "" && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
	}
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	if n == 0 {
		return math.NaN()
	}
	f, _ := strconv.ParseFloat(s[:n], 64)
	return sign * f
}

// numberJS is Number(x) for JSON values.
func numberJS(x V) float64 {
	if !x.defined {
		return math.NaN()
	}
	switch t := x.v.(type) {
	case nil:
		return 0
	case bool:
		if t {
			return 1
		}
		return 0
	case float64:
		return t
	case string:
		// Decimal numbers only; hexadecimal and exponent forms do not
		// occur in the fields that are compared (ports).
		s := strings.TrimSpace(t)
		if s == "" {
			return 0
		}
		if !decimal.MatchString(s) {
			return math.NaN()
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f
	}
	return math.NaN()
}

var decimal = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)$`)
