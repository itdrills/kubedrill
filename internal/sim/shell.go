package sim

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
)

// A small POSIX-like shell. It runs the commands of simulated containers, both
// their main process and what "kubectl exec" starts. Nothing is executed on
// the host: every command is a Go function working on the simulated file
// system and network.

const (
	maxSteps    = 6000
	maxLogLines = 600
	// horizon is how far ahead the output of an endless loop is computed.
	horizon = 12 * time.Hour
)

type stdio struct {
	in       *bufio.Reader
	out, err io.Writer
}

// process is one running command with its environment.
type process struct {
	c     *Cluster
	pod   *corev1.Pod
	rt    *podRT
	ct    *ctrRT
	spec  *corev1.Container
	v     *view
	env   map[string]string
	vars  map[string]string // shell variables that are not exported
	args  []string          // $0 $1 ...
	cwd   string
	start time.Time
	off   time.Duration  // simulated time spent so far
	tick  *time.Duration // time of the latest command, shared with subshells
	main  bool           // the container's main process
	last  int            // $?
	steps int

	// results of a main process
	endless   bool    // it never ends
	ports     []int32 // it listens on these
	server    string  // it became this kind of server
	docRoot   string
	follow    string // it prints what is appended to this file
	needStdin bool   // it wanted to read its terminal
	exiting   bool
	breaking  int
	continued bool
	oom       bool
	busy      bool
	waits     bool               // the result depends on files or the network
	hits      map[string]float64 // HTTP requests per Service
}

func (p *process) now() time.Time { return p.start.Add(p.off) }
func (p *process) stopped() bool {
	return p.endless || p.exiting || p.needStdin || p.breaking > 0 || p.continued || p.oom
}

func (p *process) abs(name string) string {
	if strings.HasPrefix(name, "/") {
		return path.Clean(name)
	}
	return path.Join(p.cwd, name)
}

func (p *process) get(name string) (string, bool) {
	if v, ok := p.vars[name]; ok {
		return v, true
	}
	v, ok := p.env[name]
	return v, ok
}

func (p *process) set(name, val string) {
	if _, ok := p.env[name]; ok {
		p.env[name] = val
		return
	}
	p.vars[name] = val
}

// ---------------------------------------------------------------------------
// Lexer and parser

type segKind int

const (
	segLit    segKind = iota // literal, quoted
	segBare                  // literal, unquoted (globs apply)
	segVar                   // ${...}
	segCmd                   // $(...)
	segArith                 // $((...))
	segQuoted                // "" keeps an empty word alive
)

type seg struct {
	kind   segKind
	text   string
	quoted bool
}

type word []seg

type token struct {
	op   string // operator, "" for words
	w    word
	here string
}

type syntaxError struct{ msg string }

func (e *syntaxError) Error() string { return e.msg }

func (w word) bare() string {
	if len(w) == 1 && w[0].kind == segBare {
		return w[0].text
	}
	return ""
}

func matching(s string, i int, open, shut byte) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'':
			if j := strings.IndexByte(s[i+1:], '\''); j >= 0 {
				i += j + 1
			}
		case open:
			depth++
		case shut:
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// dollar parses an expansion starting at s[i]=='$'.
func dollar(s string, i int, quoted bool) (seg, int, error) {
	rest := s[i+1:]
	switch {
	case strings.HasPrefix(rest, "(("):
		end := matching(s, i+1, '(', ')')
		if end < 0 {
			return seg{}, 0, &syntaxError{"unterminated arithmetic expansion"}
		}
		return seg{segArith, s[i+3 : end-1], quoted}, end + 1, nil
	case strings.HasPrefix(rest, "("):
		end := matching(s, i+1, '(', ')')
		if end < 0 {
			return seg{}, 0, &syntaxError{"unterminated command substitution"}
		}
		return seg{segCmd, s[i+2 : end], quoted}, end + 1, nil
	case strings.HasPrefix(rest, "{"):
		end := matching(s, i+1, '{', '}')
		if end < 0 {
			return seg{}, 0, &syntaxError{"bad substitution"}
		}
		return seg{segVar, s[i+2 : end], quoted}, end + 1, nil
	case rest != "" && strings.IndexByte("?#@*$!0123456789", rest[0]) >= 0:
		return seg{segVar, rest[:1], quoted}, i + 2, nil
	}
	j := i + 1
	for j < len(s) && (s[j] == '_' || unicode.IsLetter(rune(s[j])) || j > i+1 && unicode.IsDigit(rune(s[j]))) {
		j++
	}
	if j == i+1 {
		return seg{segLit, "$", quoted}, j, nil
	}
	return seg{segVar, s[i+1 : j], quoted}, j, nil
}

func lex(s string) ([]token, error) {
	var out []token
	var cur word
	inWord := false
	flush := func() {
		if inWord {
			out = append(out, token{w: cur})
		}
		cur, inWord = nil, false
	}
	add := func(g seg) {
		inWord = true
		if n := len(cur); n > 0 && g.kind == segBare && cur[n-1].kind == segBare {
			cur[n-1].text += g.text
			return
		}
		cur = append(cur, g)
	}
	var heredocs []int
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == '\\' && i+1 < len(s):
			if s[i+1] != '\n' {
				add(seg{kind: segLit, text: s[i+1 : i+2]})
			}
			i += 2
		case ch == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, &syntaxError{"unterminated quoted string"}
			}
			add(seg{kind: segLit, text: s[i+1 : i+1+j], quoted: true})
			i += j + 2
		case ch == '"':
			i++
			add(seg{kind: segQuoted})
			var lit strings.Builder
			push := func() {
				if lit.Len() > 0 {
					add(seg{kind: segLit, text: lit.String(), quoted: true})
					lit.Reset()
				}
			}
			for {
				if i >= len(s) {
					return nil, &syntaxError{"unterminated quoted string"}
				}
				if s[i] == '"' {
					i++
					break
				}
				switch {
				case s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`\n", s[i+1]) >= 0:
					if s[i+1] != '\n' {
						lit.WriteByte(s[i+1])
					}
					i += 2
				case s[i] == '$':
					push()
					g, next, err := dollar(s, i, true)
					if err != nil {
						return nil, err
					}
					add(g)
					i = next
				case s[i] == '`':
					push()
					j := strings.IndexByte(s[i+1:], '`')
					if j < 0 {
						return nil, &syntaxError{"unterminated backquote"}
					}
					add(seg{segCmd, s[i+1 : i+1+j], true})
					i += j + 2
				default:
					lit.WriteByte(s[i])
					i++
				}
			}
			push()
		case ch == '$':
			g, next, err := dollar(s, i, false)
			if err != nil {
				return nil, err
			}
			add(g)
			i = next
		case ch == '`':
			j := strings.IndexByte(s[i+1:], '`')
			if j < 0 {
				return nil, &syntaxError{"unterminated backquote"}
			}
			add(seg{segCmd, s[i+1 : i+1+j], false})
			i += j + 2
		case ch == '#' && !inWord:
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case ch == ' ' || ch == '\t' || ch == '\r':
			flush()
			i++
		case ch == '\n':
			flush()
			out = append(out, token{op: "\n"})
			i++
			for _, h := range heredocs {
				delim := ""
				for _, g := range out[h+1].w {
					delim += g.text
				}
				var body strings.Builder
				for i < len(s) {
					line, _, _ := strings.Cut(s[i:], "\n")
					i = min(len(s), i+len(line)+1)
					if line == delim {
						break
					}
					body.WriteString(line + "\n")
				}
				out[h].here = body.String()
			}
			heredocs = nil
		case strings.IndexByte(";&|<>()", ch) >= 0:
			fd := ""
			if (ch == '<' || ch == '>') && inWord && len(cur) == 1 && cur[0].kind == segBare && (cur[0].text == "1" || cur[0].text == "2") {
				fd, cur, inWord = cur[0].text, nil, false
			}
			flush()
			op := string(ch)
			for _, two := range []string{"&&", "||", ">>", "<<", ";;", ">&", "&>"} {
				if strings.HasPrefix(s[i:], two) {
					op = two
				}
			}
			i += len(op)
			if op == "<<" {
				heredocs = append(heredocs, len(out))
			}
			out = append(out, token{op: fd + op})
		default:
			add(seg{kind: segBare, text: string(ch)})
			i++
		}
	}
	flush()
	return append(out, token{op: "EOF"}), nil
}

type redir struct {
	op   string
	w    word
	here string
}

type node struct {
	kind   string // simple pipe and or seq if while until for group sub not bg
	words  []word
	redirs []redir
	kids   []*node
	els    *node
	name   string
}

type parser struct {
	t []token
	i int
}

func (p *parser) peek() token { return p.t[p.i] }
func (p *parser) kw() string  { return p.t[p.i].w.bare() }

func (p *parser) skipNL() {
	for p.peek().op == "\n" || p.peek().op == ";" {
		p.i++
	}
}

func (p *parser) unexpected() error {
	t := p.peek()
	s := t.op
	if s == "" {
		s = t.w.bare()
	}
	if s == "EOF" {
		return &syntaxError{"syntax error: unexpected end of file"}
	}
	if s == "\n" {
		s = "newline"
	}
	return &syntaxError{fmt.Sprintf("syntax error: unexpected %q", s)}
}

func parseShell(src string) (*node, error) {
	t, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{t: t}
	n, err := p.list()
	if err != nil {
		return nil, err
	}
	if p.peek().op != "EOF" {
		return nil, p.unexpected()
	}
	return n, nil
}

func (p *parser) list(end ...string) (*node, error) {
	seq := &node{kind: "seq"}
	for {
		p.skipNL()
		t := p.peek()
		if t.op == "EOF" || t.op == ")" || t.op == "" && slices.Contains(end, p.kw()) && p.kw() != "" {
			return seq, nil
		}
		n, err := p.andor()
		if err != nil {
			return nil, err
		}
		if p.peek().op == "&" {
			p.i++
			n = &node{kind: "bg", kids: []*node{n}}
		} else if op := p.peek().op; op != ";" && op != "\n" && op != "EOF" && op != ")" {
			return nil, p.unexpected()
		}
		seq.kids = append(seq.kids, n)
	}
}

func (p *parser) andor() (*node, error) {
	l, err := p.pipe()
	for err == nil && (p.peek().op == "&&" || p.peek().op == "||") {
		kind := "and"
		if p.peek().op == "||" {
			kind = "or"
		}
		p.i++
		p.skipNL()
		var r *node
		if r, err = p.pipe(); err == nil {
			l = &node{kind: kind, kids: []*node{l, r}}
		}
	}
	return l, err
}

func (p *parser) pipe() (*node, error) {
	if p.kw() == "!" {
		p.i++
		n, err := p.pipe()
		return &node{kind: "not", kids: []*node{n}}, err
	}
	n, err := p.command()
	if err != nil || p.peek().op != "|" {
		return n, err
	}
	out := &node{kind: "pipe", kids: []*node{n}}
	for p.peek().op == "|" {
		p.i++
		p.skipNL()
		if n, err = p.command(); err != nil {
			return nil, err
		}
		out.kids = append(out.kids, n)
	}
	return out, nil
}

func (p *parser) expect(kw string) error {
	if p.kw() != kw {
		return p.unexpected()
	}
	p.i++
	return nil
}

func (p *parser) command() (n *node, err error) {
	switch p.kw() {
	case "if":
		p.i++
		n, err = p.ifTail()
	case "while", "until":
		n = &node{kind: p.kw()}
		p.i++
		var cond, body *node
		if cond, err = p.list("do"); err == nil {
			if err = p.expect("do"); err == nil {
				if body, err = p.list("done"); err == nil {
					err = p.expect("done")
				}
			}
		}
		n.kids = []*node{cond, body}
	case "for":
		p.i++
		n = &node{kind: "for", name: p.kw()}
		p.i++
		p.skipNL()
		if p.kw() == "in" {
			for p.i++; p.peek().op == ""; p.i++ {
				n.words = append(n.words, p.peek().w)
			}
		}
		p.skipNL()
		var body *node
		if err = p.expect("do"); err == nil {
			if body, err = p.list("done"); err == nil {
				err = p.expect("done")
			}
		}
		n.kids = []*node{body}
	case "{":
		p.i++
		if n, err = p.list("}"); err == nil {
			err = p.expect("}")
		}
		n = &node{kind: "group", kids: []*node{n}}
	case "case", "function", "select":
		return nil, &syntaxError{p.kw() + ": not supported by the simulated shell"}
	case "then", "fi", "do", "done", "else", "elif", "}":
		return nil, p.unexpected()
	default:
		if p.peek().op == "(" {
			p.i++
			if n, err = p.list(); err == nil {
				if p.peek().op != ")" {
					return nil, p.unexpected()
				}
				p.i++
			}
			n = &node{kind: "sub", kids: []*node{n}}
			break
		}
		n = &node{kind: "simple"}
	}
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.op == "" && n.kind == "simple" {
			n.words = append(n.words, t.w)
			p.i++
			continue
		}
		if strings.ContainsAny(t.op, "<>") {
			p.i++
			if p.peek().op != "" {
				return nil, p.unexpected()
			}
			n.redirs = append(n.redirs, redir{t.op, p.peek().w, t.here})
			p.i++
			continue
		}
		break
	}
	if n.kind == "simple" && len(n.words) == 0 && len(n.redirs) == 0 {
		return nil, p.unexpected()
	}
	return n, nil
}

func (p *parser) ifTail() (*node, error) {
	cond, err := p.list("then")
	if err != nil {
		return nil, err
	}
	if err = p.expect("then"); err != nil {
		return nil, err
	}
	body, err := p.list("else", "elif", "fi")
	if err != nil {
		return nil, err
	}
	n := &node{kind: "if", kids: []*node{cond, body}}
	switch p.kw() {
	case "elif":
		p.i++
		n.els, err = p.ifTail()
		return n, err
	case "else":
		p.i++
		if n.els, err = p.list("fi"); err != nil {
			return nil, err
		}
	}
	return n, p.expect("fi")
}

// ---------------------------------------------------------------------------
// Expansion

func (p *process) expandVar(s string) string {
	switch s {
	case "?":
		return strconv.Itoa(p.last)
	case "$":
		return "1"
	case "#":
		return strconv.Itoa(max(0, len(p.args)-1))
	case "@", "*":
		if len(p.args) > 1 {
			return strings.Join(p.args[1:], " ")
		}
		return ""
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n < len(p.args) {
			return p.args[n]
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(s, "#"); ok {
		v, _ := p.get(rest)
		return strconv.Itoa(len(v))
	}
	i := 0
	for i < len(s) && (s[i] == '_' || unicode.IsLetter(rune(s[i])) || unicode.IsDigit(rune(s[i]))) {
		i++
	}
	name, op := s[:i], s[i:]
	v, ok := p.get(name)
	sub := func(t string) string {
		t, _ = p.expandText(t)
		return t
	}
	switch {
	case strings.HasPrefix(op, ":-"):
		if v == "" {
			return sub(op[2:])
		}
	case strings.HasPrefix(op, "-"):
		if !ok {
			return sub(op[1:])
		}
	case strings.HasPrefix(op, ":="):
		if v == "" {
			v = sub(op[2:])
			p.set(name, v)
		}
	case strings.HasPrefix(op, ":+"):
		if v != "" {
			return sub(op[2:])
		}
	case strings.HasPrefix(op, "%%"), strings.HasPrefix(op, "%"):
		pat := strings.TrimLeft(op, "%")
		long := strings.HasPrefix(op, "%%")
		for i := range v {
			j := len(v) - i
			if long {
				j = i
			}
			if m, _ := path.Match(sub(pat), v[j:]); m {
				return v[:j]
			}
		}
	case strings.HasPrefix(op, "#"):
		pat := strings.TrimLeft(op, "#")
		for i := 0; i <= len(v); i++ {
			j := i
			if strings.HasPrefix(op, "##") {
				j = len(v) - i
			}
			if m, _ := path.Match(sub(pat), v[:j]); m {
				return v[j:]
			}
		}
	}
	return v
}

// expandText expands a string as if it were in double quotes.
func (p *process) expandText(s string) (string, error) {
	t, err := lex("\"" + strings.ReplaceAll(s, "\"", "\\\"") + "\"")
	if err != nil {
		return s, err
	}
	var b strings.Builder
	for _, g := range t[0].w {
		b.WriteString(p.segment(g))
	}
	return b.String(), nil
}

func (p *process) segment(g seg) string {
	switch g.kind {
	case segVar:
		return p.expandVar(g.text)
	case segArith:
		t, _ := p.expandText(g.text)
		return strconv.FormatInt(p.arith(t), 10)
	case segCmd:
		var b bytes.Buffer
		sub := p.child()
		sub.script(g.text, stdio{in: bufio.NewReader(strings.NewReader("")), out: &b, err: io.Discard})
		p.off, p.steps, p.last, p.waits = sub.off, sub.steps, sub.last, sub.waits
		p.needStdin = p.needStdin || sub.needStdin
		return strings.TrimRight(b.String(), "\n")
	}
	return g.text
}

func (p *process) child() *process {
	sub := *p
	sub.env, sub.vars = map[string]string{}, map[string]string{}
	for k, v := range p.env {
		sub.env[k] = v
	}
	for k, v := range p.vars {
		sub.vars[k] = v
	}
	return &sub
}

func (p *process) expand(w word) []string {
	var fields []string
	var b strings.Builder
	have, glob := false, false
	for _, g := range w {
		val := p.segment(g)
		if g.kind == segBare {
			glob = glob || strings.ContainsAny(val, "*?[")
			if len(w) >= 1 && b.Len() == 0 && !have && (val == "~" || strings.HasPrefix(val, "~/")) {
				val = "/root" + val[1:]
			}
		}
		if g.quoted || g.kind == segLit || g.kind == segBare || g.kind == segQuoted {
			b.WriteString(val)
			have = true
			continue
		}
		parts := strings.Fields(val)
		if val != "" && unicode.IsSpace(rune(val[0])) && have {
			fields, have = append(fields, b.String()), false
			b.Reset()
		}
		for i, f := range parts {
			if i > 0 {
				fields = append(fields, b.String())
				b.Reset()
			}
			b.WriteString(f)
			have = true
		}
	}
	if have {
		fields = append(fields, b.String())
	}
	if !glob {
		return fields
	}
	var out []string
	for _, f := range fields {
		if m := p.glob(f); len(m) > 0 {
			out = append(out, m...)
		} else {
			out = append(out, f)
		}
	}
	return out
}

func (p *process) glob(pat string) []string {
	if !strings.ContainsAny(pat, "*?[") {
		return nil
	}
	full := p.abs(pat)
	cur := []string{"/"}
	for _, part := range strings.Split(strings.TrimPrefix(full, "/"), "/") {
		var next []string
		for _, d := range cur {
			if !strings.ContainsAny(part, "*?[") {
				if f := p.v.stat(path.Join(d, part)); f != nil {
					next = append(next, path.Join(d, part))
				}
				continue
			}
			for _, n := range p.v.list(d) {
				if m, _ := path.Match(part, n); m && !strings.HasPrefix(n, ".") {
					next = append(next, path.Join(d, n))
				}
			}
		}
		cur = next
	}
	if !strings.HasPrefix(pat, "/") {
		for i := range cur {
			cur[i] = strings.TrimPrefix(strings.TrimPrefix(cur[i], p.cwd), "/")
		}
	}
	return cur
}

// arith evaluates + - * / % and comparisons with the usual precedence.
func (p *process) arith(s string) int64 {
	var toks []string
	for i := 0; i < len(s); {
		switch {
		case unicode.IsSpace(rune(s[i])):
			i++
		case unicode.IsDigit(rune(s[i])) || unicode.IsLetter(rune(s[i])) || s[i] == '_':
			j := i
			for j < len(s) && (unicode.IsDigit(rune(s[j])) || unicode.IsLetter(rune(s[j])) || s[j] == '_') {
				j++
			}
			toks = append(toks, s[i:j])
			i = j
		default:
			n := 1
			if i+1 < len(s) && slices.Contains([]string{"==", "!=", "<=", ">=", "&&", "||"}, s[i:i+2]) {
				n = 2
			}
			toks = append(toks, s[i:i+n])
			i += n
		}
	}
	pos := 0
	prec := map[string]int{"||": 1, "&&": 2, "==": 3, "!=": 3, "<": 4, ">": 4, "<=": 4, ">=": 4, "+": 5, "-": 5, "*": 6, "/": 6, "%": 6}
	b := func(v bool) int64 {
		if v {
			return 1
		}
		return 0
	}
	var expr func(minPrec int) int64
	atom := func() int64 {
		if pos >= len(toks) {
			return 0
		}
		t := toks[pos]
		pos++
		switch t {
		case "(":
			v := expr(1)
			pos++
			return v
		case "-":
			return -expr(7)
		case "!":
			return b(expr(7) == 0)
		}
		if n, err := strconv.ParseInt(t, 0, 64); err == nil {
			return n
		}
		v, _ := p.get(t)
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 0, 64)
		return n
	}
	expr = func(minPrec int) int64 {
		l := atom()
		for pos < len(toks) && prec[toks[pos]] >= minPrec && prec[toks[pos]] > 0 {
			op := toks[pos]
			pos++
			r := expr(prec[op] + 1)
			switch op {
			case "+":
				l += r
			case "-":
				l -= r
			case "*":
				l *= r
			case "/", "%":
				if r == 0 {
					return 0
				}
				if op == "/" {
					l /= r
				} else {
					l %= r
				}
			case "==":
				l = b(l == r)
			case "!=":
				l = b(l != r)
			case "<":
				l = b(l < r)
			case ">":
				l = b(l > r)
			case "<=":
				l = b(l <= r)
			case ">=":
				l = b(l >= r)
			case "&&":
				l = b(l != 0 && r != 0)
			case "||":
				l = b(l != 0 || r != 0)
			}
		}
		return l
	}
	return expr(1)
}

// ---------------------------------------------------------------------------
// Execution

func (p *process) script(src string, io stdio) int {
	n, err := parseShell(src)
	if err != nil {
		_, _ = fmt.Fprintf(io.err, "sh: %s\n", err)
		p.last = 2
		return 2
	}
	p.last = p.run(n, io)
	return p.last
}

func (p *process) run(n *node, std stdio) int {
	if p.stopped() {
		return p.last
	}
	*p.tick = p.off
	if p.steps++; p.steps > maxSteps || p.off > horizon {
		if p.main {
			p.endless = true
		} else {
			p.exiting = true
			_, _ = fmt.Fprintln(std.err, "sh: stopped: the command runs too long for the simulator")
		}
		return 1
	}
	if n.kind != "simple" && len(n.redirs) > 0 {
		next, done, ok := p.redirect(n.redirs, std)
		if !ok {
			p.last = 1
			return 1
		}
		defer done()
		std = next
	}
	switch n.kind {
	case "seq":
		for _, k := range n.kids {
			p.last = p.run(k, std)
			if p.stopped() {
				break
			}
		}
	case "group":
		p.last = p.run(n.kids[0], std)
	case "sub":
		sub := p.child()
		p.last = sub.run(n.kids[0], std)
		p.adopt(sub)
	case "bg":
		// Background work runs at its own pace, the shell continues at once.
		sub := p.child()
		sub.run(n.kids[0], std)
		p.steps = sub.steps
		p.ports = append(p.ports, sub.ports...)
		if sub.server != "" {
			p.server, p.docRoot = sub.server, sub.docRoot
		}
		p.last = 0
	case "not":
		p.last = b2i(p.run(n.kids[0], std) == 0)
	case "and":
		if p.last = p.run(n.kids[0], std); p.last == 0 && !p.stopped() {
			p.last = p.run(n.kids[1], std)
		}
	case "or":
		if p.last = p.run(n.kids[0], std); p.last != 0 && !p.stopped() {
			p.last = p.run(n.kids[1], std)
		}
	case "pipe":
		in := std.in
		for i, k := range n.kids {
			var buf bytes.Buffer
			out := io.Writer(&buf)
			if i == len(n.kids)-1 {
				out = std.out
			}
			sub := p.child()
			p.last = sub.run(k, stdio{in: in, out: out, err: std.err})
			sub.exiting = false
			p.adopt(sub)
			in = bufio.NewReader(&buf)
		}
	case "if":
		cond := p.run(n.kids[0], std)
		if p.stopped() {
			break
		}
		p.last = 0
		if cond == 0 {
			p.last = p.run(n.kids[1], std)
		} else if n.els != nil {
			p.last = p.run(n.els, std)
		}
	case "while", "until":
		status := 0
		for !p.stopped() {
			if cond := p.run(n.kids[0], std); p.stopped() || (cond == 0) != (n.kind == "while") {
				break
			}
			before := p.off
			status = p.run(n.kids[1], std)
			if p.loopControl() {
				break
			}
			if p.off == before {
				p.off += 10 * time.Millisecond
			}
		}
		p.last = status
	case "for":
		var vals []string
		for _, w := range n.words {
			vals = append(vals, p.expand(w)...)
		}
		for _, v := range vals {
			p.set(n.name, v)
			p.last = p.run(n.kids[0], std)
			if p.loopControl() || p.stopped() {
				break
			}
		}
	case "simple":
		p.last = p.simple(n, std)
	}
	return p.last
}

// loopControl handles break and continue; it reports whether to leave the loop.
func (p *process) loopControl() bool {
	if p.breaking > 0 {
		p.breaking--
		return true
	}
	p.continued = false
	return p.stopped()
}

func (p *process) adopt(sub *process) {
	p.off, p.steps = sub.off, sub.steps
	p.endless, p.needStdin, p.oom, p.waits, p.busy = sub.endless, sub.needStdin, sub.oom, sub.waits, sub.busy
	if sub.server != "" || len(sub.ports) > 0 {
		p.server, p.docRoot, p.ports = sub.server, sub.docRoot, sub.ports
	}
	if sub.follow != "" {
		p.follow = sub.follow
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

type fileWriter struct {
	p      *process
	path   string
	append bool
}

func (w *fileWriter) Write(b []byte) (int, error) {
	if w.path == "/dev/null" {
		return len(b), nil
	}
	if e := w.p.v.write(w.path, b, w.append, w.p.now()); e != "" {
		return 0, fmt.Errorf("%s", e)
	}
	w.append = true
	return len(b), nil
}

func (p *process) redirect(rs []redir, std stdio) (stdio, func(), bool) {
	for _, r := range rs {
		if r.op == "<<" {
			body, _ := p.expandText(r.here)
			std.in = bufio.NewReader(strings.NewReader(body))
			continue
		}
		target := strings.Join(p.expand(r.w), " ")
		fd := strings.TrimRight(r.op, "<>&")
		op := strings.TrimLeft(r.op, "12")
		switch op {
		case "<":
			d, e := p.v.read(p.abs(target))
			if e != "" {
				_, _ = fmt.Fprintf(std.err, "sh: can't open %s: %s\n", target, strings.ToLower(e[:1])+e[1:])
				return std, nil, false
			}
			std.in = bufio.NewReader(bytes.NewReader(d))
		case ">&":
			if fd == "2" && target == "1" {
				std.err = std.out
			} else if target == "2" {
				std.out = std.err
			}
		case ">", ">>", "&>":
			full := p.abs(target)
			out := std.out
			switch full {
			case "/dev/null":
				out = io.Discard
			case "/dev/stderr", "/proc/1/fd/2", "/proc/self/fd/2":
				out = std.err
			case "/dev/stdout", "/proc/1/fd/1", "/proc/self/fd/1":
			default:
				if e := p.v.write(full, nil, op == ">>", p.now()); e != "" {
					_, _ = fmt.Fprintf(std.err, "sh: can't create %s: %s\n", target, shellErr(e))
					return std, nil, false
				}
				out = &fileWriter{p: p, path: full, append: true}
			}
			if fd == "2" {
				std.err = out
			} else {
				std.out = out
			}
			if op == "&>" {
				std.err = out
			}
		}
	}
	return std, func() {}, true
}

func shellErr(e string) string {
	if e == errNoEnt {
		return "nonexistent directory"
	}
	return e
}

func isAssign(w word) (string, word, bool) {
	if len(w) == 0 || w[0].kind != segBare {
		return "", nil, false
	}
	name, val, ok := strings.Cut(w[0].text, "=")
	if !ok || name == "" || unicode.IsDigit(rune(name[0])) {
		return "", nil, false
	}
	for _, r := range name {
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return "", nil, false
		}
	}
	return name, append(word{{kind: segBare, text: val}}, w[1:]...), true
}

func (p *process) simple(n *node, std stdio) int {
	words := n.words
	assigns := map[string]string{}
	var order []string
	for len(words) > 0 {
		name, val, ok := isAssign(words[0])
		if !ok {
			break
		}
		var b strings.Builder
		for _, g := range val {
			b.WriteString(p.segment(g))
		}
		assigns[name] = b.String()
		order = append(order, name)
		words = words[1:]
	}
	var argv []string
	for _, w := range words {
		argv = append(argv, p.expand(w)...)
	}
	std, _, ok := p.redirect(n.redirs, std)
	if !ok {
		return 1
	}
	if len(argv) == 0 {
		for _, k := range order {
			p.set(k, assigns[k])
		}
		return 0
	}
	if len(assigns) > 0 {
		saved := p.env
		p.env = map[string]string{}
		for k, v := range saved {
			p.env[k] = v
		}
		for k, v := range assigns {
			p.env[k] = v
		}
		defer func() { p.env = saved }()
	}
	return p.call(argv, std)
}

// exec starts a command like execve: without a shell.
func (p *process) call(argv []string, std stdio) int {
	name := path.Base(argv[0])
	if b, ok := builtins[name]; ok && !strings.Contains(argv[0], "/") {
		return b(p, argv, std)
	}
	fn, ok := commands[name]
	if !ok || !hasTool(profileOf(p.spec.Image), name) {
		if strings.Contains(argv[0], "/") {
			if f := p.v.stat(p.abs(argv[0])); f != nil && !f.Dir {
				return p.runFile(argv, f, std)
			}
		}
		_, _ = fmt.Fprintf(std.err, "sh: %s: not found\n", argv[0])
		return 127
	}
	return fn(p, argv, std)
}

func (p *process) runFile(argv []string, f *File, std stdio) int {
	if f.Mode&0o111 == 0 {
		_, _ = fmt.Fprintf(std.err, "sh: %s: Permission denied\n", argv[0])
		return 126
	}
	sub := p.child()
	sub.args = argv
	code := sub.script(string(f.Data), std)
	sub.exiting = false
	p.adopt(sub)
	return code
}
