package sim

import (
	"bytes"
	"crypto/md5" //nolint:gosec // md5sum is a command, not a security feature
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

type command func(p *process, argv []string, std stdio) int

var builtins, commands map[string]command

// shellTools are available in every image that has a shell.
var shellTools = strings.Fields(`sh bash ash dash cat ls env printenv hostname id whoami date sleep touch mkdir rm rmdir cp mv ln head tail grep egrep wc sort uniq cut
	tr sed awk seq basename dirname df mount uname chmod chown stat md5sum sha256sum base64 tee dd timeout nproc echo printf pwd test [ true false which find xargs sync du yes readlink tar`)

// busyboxTools come with busybox and alpine.
var busyboxTools = strings.Fields("ps top nslookup wget nc ping telnet vi free httpd ip ifconfig netstat kill")

func hasTool(p *ImageProfile, name string) bool {
	if p.NoShell {
		return false
	}
	if p == defaultProfile {
		return true
	}
	return slices.Contains(shellTools, name) || slices.Contains(p.Tools, name) || p.Busybox && slices.Contains(busyboxTools, name)
}

func fail(std stdio, format string, a ...any) int {
	_, _ = fmt.Fprintf(std.err, format+"\n", a...)
	return 1
}

// opts splits flags from operands. Flags listed in withArg take a value.
func opts(argv []string, withArg string) (map[string]string, []string) {
	flags := map[string]string{}
	var rest []string
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			return flags, append(rest, argv[i+1:]...)
		}
		if strings.HasPrefix(a, "--") {
			k, v, _ := strings.Cut(a[2:], "=")
			flags["--"+k] = v
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			rest = append(rest, a)
			continue
		}
		for j := 1; j < len(a); j++ {
			k := a[j : j+1]
			if strings.Contains(withArg, k) {
				if j+1 < len(a) {
					flags[k] = a[j+1:]
				} else if i+1 < len(argv) {
					i++
					flags[k] = argv[i]
				}
				break
			}
			flags[k] = "true"
		}
	}
	return flags, rest
}

func has(f map[string]string, k ...string) bool {
	for _, x := range k {
		if _, ok := f[x]; ok {
			return true
		}
	}
	return false
}

// inputs reads the operands of a filter, or stdin without operands.
func (p *process) inputs(name string, files []string, std stdio) ([]byte, int) {
	if len(files) == 0 || len(files) == 1 && files[0] == "-" {
		return p.readAll(std), 0
	}
	var out []byte
	code := 0
	for _, f := range files {
		d, e := p.v.read(p.abs(f))
		if e != "" {
			code = fail(std, "%s: %s: %s", name, f, e)
			continue
		}
		out = append(out, d...)
	}
	return out, code
}

func (p *process) readAll(std stdio) []byte {
	if std.in == nil {
		p.needStdin = true
		return nil
	}
	b, _ := io.ReadAll(std.in)
	return b
}

func lines(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" && len(b) == 0 {
		return nil
	}
	return strings.Split(s, "\n")
}

func unescape(s string) string {
	r := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r", `\\`, `\`, `\"`, `"`, `\e`, "\x1b", `\033`, "\x1b")
	return r.Replace(s)
}

func format(f string, args []string) string {
	re := regexp.MustCompile(`%[-0-9.]*[sdcqfx%]`)
	var b strings.Builder
	for {
		used := 0
		b.WriteString(re.ReplaceAllStringFunc(f, func(v string) string {
			if v == "%%" {
				return "%"
			}
			a := ""
			if used < len(args) {
				a = args[used]
			}
			used++
			switch v[len(v)-1] {
			case 'd', 'x':
				n, _ := strconv.ParseInt(strings.TrimSpace(a), 0, 64)
				return fmt.Sprintf(v, n)
			case 'f':
				n, _ := strconv.ParseFloat(strings.TrimSpace(a), 64)
				return fmt.Sprintf(v, n)
			case 'c':
				return a[:min(1, len(a))]
			}
			return fmt.Sprintf(v, a)
		}))
		if used == 0 || used >= len(args) {
			return b.String()
		}
		args = args[used:]
	}
}

func parseSeconds(s string) (time.Duration, bool) {
	if s == "infinity" || s == "inf" {
		return horizon * 1000, true
	}
	unit := time.Second
	switch {
	case strings.HasSuffix(s, "s"):
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "m"):
		s, unit = s[:len(s)-1], time.Minute
	case strings.HasSuffix(s, "h"):
		s, unit = s[:len(s)-1], time.Hour
	case strings.HasSuffix(s, "d"):
		s, unit = s[:len(s)-1], 24*time.Hour
	}
	f, err := strconv.ParseFloat(s, 64)
	return time.Duration(f * float64(unit)), err == nil
}

func (p *process) user() (int64, string) {
	if p.v.uid == 0 {
		return 0, "root"
	}
	if p.v.uid == 65534 {
		return 65534, "nobody"
	}
	return p.v.uid, ""
}

func modeString(f *File) string {
	b := []byte("----------")
	if f.Dir {
		b[0] = 'd'
	}
	m := f.Mode
	if m == 0 {
		m = 0o644
	}
	for i, r := range "rwxrwxrwx" {
		if m&(1<<(8-i)) != 0 {
			b[i+1] = byte(r)
		}
	}
	return string(b)
}

func init() {
	builtins = map[string]command{
		":":    func(*process, []string, stdio) int { return 0 },
		"trap": func(*process, []string, stdio) int { return 0 },
		"wait": func(p *process, _ []string, _ stdio) int {
			if p.main && p.server != "" {
				p.endless = true
			}
			return 0
		},
		"set":   func(*process, []string, stdio) int { return 0 },
		"umask": func(*process, []string, stdio) int { return 0 },
		"exit": func(p *process, a []string, _ stdio) int {
			p.exiting = true
			if len(a) > 1 {
				n, _ := strconv.Atoi(a[1])
				return n & 255
			}
			return p.last
		},
		"return": func(p *process, _ []string, _ stdio) int { return p.last },
		"break":  func(p *process, _ []string, _ stdio) int { p.breaking = 1; return 0 },
		"continue": func(p *process, _ []string, _ stdio) int {
			p.continued = true
			return 0
		},
		"exec": func(p *process, a []string, std stdio) int {
			if len(a) == 1 {
				return 0
			}
			code := p.call(a[1:], std)
			p.exiting = true
			return code
		},
		"eval": func(p *process, a []string, std stdio) int { return p.script(strings.Join(a[1:], " "), std) },
		"cd": func(p *process, a []string, std stdio) int {
			to := "/root"
			if len(a) > 1 {
				to = p.abs(a[1])
			}
			if f := p.v.stat(to); f == nil || !f.Dir {
				return fail(std, "sh: cd: can't cd to %s: No such file or directory", a[1])
			}
			p.cwd = to
			return 0
		},
		"export": func(p *process, a []string, std stdio) int {
			if len(a) == 1 {
				for _, k := range sortedKeys(p.env) {
					_, _ = fmt.Fprintf(std.out, "export %s='%s'\n", k, p.env[k])
				}
			}
			for _, x := range a[1:] {
				k, v, ok := strings.Cut(x, "=")
				if !ok {
					v, _ = p.get(k)
				}
				delete(p.vars, k)
				p.env[k] = v
			}
			return 0
		},
		"unset": func(p *process, a []string, _ stdio) int {
			for _, k := range a[1:] {
				delete(p.env, k)
				delete(p.vars, k)
			}
			return 0
		},
		"read": func(p *process, a []string, std stdio) int {
			_, names := opts(a, "pt")
			if std.in == nil {
				p.needStdin = true
				return 1
			}
			l, err := std.in.ReadString('\n')
			f := strings.Fields(l)
			for i, n := range names {
				switch {
				case i >= len(f):
					p.set(n, "")
				case i == len(names)-1:
					p.set(n, strings.Join(f[i:], " "))
				default:
					p.set(n, f[i])
				}
			}
			return b2i(err != nil && l == "")
		},
		"type": cmdWhich, "command": func(p *process, a []string, std stdio) int {
			if len(a) > 2 && a[1] == "-v" {
				return cmdWhich(p, a[1:], std)
			}
			return p.call(a[1:], std)
		},
	}
	commands = map[string]command{
		"true":  func(*process, []string, stdio) int { return 0 },
		"sync":  func(*process, []string, stdio) int { return 0 },
		"false": func(*process, []string, stdio) int { return 1 },
		"echo": func(p *process, a []string, std stdio) int {
			nl, esc := "\n", false
			a = a[1:]
			for len(a) > 0 && len(a[0]) > 1 && a[0][0] == '-' && strings.Trim(a[0][1:], "neE") == "" {
				if strings.Contains(a[0], "n") {
					nl = ""
				}
				esc = esc || strings.Contains(a[0], "e")
				a = a[1:]
			}
			s := strings.Join(a, " ")
			if esc {
				s = unescape(s)
			}
			_, err := io.WriteString(std.out, s+nl)
			return b2i(err != nil)
		},
		"printf": func(p *process, a []string, std stdio) int {
			if len(a) > 1 {
				_, _ = io.WriteString(std.out, format(unescape(a[1]), a[2:]))
			}
			return 0
		},
		"pwd":  func(p *process, _ []string, std stdio) int { _, _ = fmt.Fprintln(std.out, p.cwd); return 0 },
		"sh":   cmdShell,
		"bash": cmdShell, "ash": cmdShell, "dash": cmdShell,
		"env": func(p *process, a []string, std stdio) int {
			for i := 1; i < len(a); i++ {
				k, v, ok := strings.Cut(a[i], "=")
				if !ok {
					return p.call(a[i:], std)
				}
				p.env[k] = v
			}
			for _, k := range envOrder(p.env) {
				_, _ = fmt.Fprintf(std.out, "%s=%s\n", k, p.env[k])
			}
			return 0
		},
		"printenv": func(p *process, a []string, std stdio) int {
			if len(a) == 1 {
				return commands["env"](p, a, std)
			}
			code := 0
			for _, k := range a[1:] {
				if v, ok := p.env[k]; ok {
					_, _ = fmt.Fprintln(std.out, v)
				} else {
					code = 1
				}
			}
			return code
		},
		"hostname": func(p *process, a []string, std stdio) int {
			f, _ := opts(a, "")
			h := podHostname(p.pod)
			switch {
			case has(f, "i", "I"):
				h = p.rt.IP
			case has(f, "f") && p.pod.Spec.Subdomain != "":
				h += "." + p.pod.Spec.Subdomain + "." + p.pod.Namespace + ".svc.cluster.local"
			}
			_, _ = fmt.Fprintln(std.out, h)
			return 0
		},
		"id": func(p *process, a []string, std stdio) int {
			f, _ := opts(a, "")
			uid, name := p.user()
			gid := int64(0)
			if s := p.pod.Spec.SecurityContext; s != nil && s.RunAsGroup != nil {
				gid = *s.RunAsGroup
			}
			if s := p.spec.SecurityContext; s != nil && s.RunAsGroup != nil {
				gid = *s.RunAsGroup
			}
			named := func(n int64) string {
				switch n {
				case 0:
					return "0(root)"
				case 65534:
					return "65534(nobody)"
				}
				return strconv.FormatInt(n, 10)
			}
			groups := []int64{gid}
			if s := p.pod.Spec.SecurityContext; s != nil {
				if s.FSGroup != nil {
					groups = append(groups, *s.FSGroup)
				}
				groups = append(groups, s.SupplementalGroups...)
			}
			switch {
			case has(f, "u") && has(f, "n"):
				if name == "" {
					return fail(std, "id: unknown ID %d", uid)
				}
				_, _ = fmt.Fprintln(std.out, name)
			case has(f, "u"):
				_, _ = fmt.Fprintln(std.out, uid)
			case has(f, "g"):
				_, _ = fmt.Fprintln(std.out, gid)
			default:
				s := fmt.Sprintf("uid=%s gid=%s", named(uid), named(gid))
				if len(groups) > 1 || uid == 0 {
					var g []string
					for _, x := range groups {
						g = append(g, named(x))
					}
					s += " groups=" + strings.Join(g, ",")
				}
				_, _ = fmt.Fprintln(std.out, s)
			}
			return 0
		},
		"whoami": func(p *process, _ []string, std stdio) int {
			uid, name := p.user()
			if name == "" {
				return fail(std, "whoami: unknown uid %d", uid)
			}
			_, _ = fmt.Fprintln(std.out, name)
			return 0
		},
		"date": func(p *process, a []string, std stdio) int {
			t := p.now().UTC()
			for _, x := range a[1:] {
				if strings.HasPrefix(x, "+") {
					r := strings.NewReplacer("%Y", t.Format("2006"), "%m", t.Format("01"), "%d", t.Format("02"), "%H", t.Format("15"), "%M", t.Format("04"),
						"%S", t.Format("05"), "%s", strconv.FormatInt(t.Unix(), 10), "%F", t.Format("2006-01-02"), "%T", t.Format("15:04:05"), "%y", t.Format("06"), "%b", t.Format("Jan"), "%a", t.Format("Mon"), "%Z", "UTC")
					_, _ = fmt.Fprintln(std.out, r.Replace(x[1:]))
					return 0
				}
			}
			_, _ = fmt.Fprintln(std.out, t.Format("Mon Jan _2 15:04:05 UTC 2006"))
			return 0
		},
		"sleep": func(p *process, a []string, std stdio) int {
			if len(a) < 2 {
				return fail(std, "sleep: missing operand")
			}
			for _, x := range a[1:] {
				d, ok := parseSeconds(x)
				if !ok {
					return fail(std, "sleep: invalid number '%s'", x)
				}
				p.off += d
			}
			if p.main && p.off > horizon {
				p.endless = true
			}
			return 0
		},
		"timeout": func(p *process, a []string, std stdio) int {
			f, rest := opts(a, "tks")
			if t, ok := f["t"]; ok {
				rest = append([]string{t}, rest...)
			}
			if len(rest) < 2 {
				return fail(std, "Usage: timeout [-s SIG] SECS PROG ARGS")
			}
			d, _ := parseSeconds(rest[0])
			sub := p.child()
			code := sub.call(rest[1:], std)
			if sub.off-p.off > d || sub.endless {
				p.off += d
				return 143
			}
			p.adopt(sub)
			return code
		},
		"cat": func(p *process, a []string, std stdio) int {
			_, files := opts(a, "")
			if len(files) == 0 {
				files = []string{"-"}
			}
			code := 0
			for _, f := range files {
				if f == "-" {
					_, _ = std.out.Write(p.readAll(std))
					continue
				}
				d, e := p.v.read(p.abs(f))
				if e != "" {
					if p.spec != nil && profileOf(p.spec.Image).Busybox {
						code = fail(std, "cat: can't open '%s': %s", f, e)
					} else {
						code = fail(std, "cat: %s: %s", f, e)
					}
					continue
				}
				_, _ = std.out.Write(d)
			}
			return code
		},
		"ls": cmdLs,
		"touch": func(p *process, a []string, std stdio) int {
			_, files := opts(a, "dt")
			code := 0
			for _, f := range files {
				if e := p.v.write(p.abs(f), nil, true, p.now()); e != "" && e != errIsDir {
					code = fail(std, "touch: %s: %s", f, e)
				}
			}
			return code
		},
		"mkdir": func(p *process, a []string, std stdio) int {
			f, dirs := opts(a, "m")
			code := 0
			for _, d := range dirs {
				full := p.abs(d)
				if has(f, "p", "--parents") {
					parts := strings.Split(strings.Trim(full, "/"), "/")
					for i := range parts {
						if e := p.v.mkdir("/"+strings.Join(parts[:i+1], "/"), p.now()); e != "" && e != errExists {
							code = fail(std, "mkdir: can't create directory '%s': %s", d, e)
							break
						}
					}
				} else if e := p.v.mkdir(full, p.now()); e != "" {
					code = fail(std, "mkdir: can't create directory '%s': %s", d, e)
				}
			}
			return code
		},
		"rm": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "")
			code := 0
			for _, x := range files {
				st := p.v.stat(p.abs(x))
				switch {
				case st == nil:
					if !has(f, "f") {
						code = fail(std, "rm: can't remove '%s': %s", x, errNoEnt)
					}
				case st.Dir && !has(f, "r", "R"):
					code = fail(std, "rm: '%s' is a directory", x)
				default:
					if e := p.v.remove(p.abs(x), p.now()); e != "" {
						code = fail(std, "rm: can't remove '%s': %s", x, e)
					}
				}
			}
			return code
		},
		"rmdir": func(p *process, a []string, std stdio) int {
			for _, x := range a[1:] {
				if len(p.v.list(p.abs(x))) > 0 {
					return fail(std, "rmdir: '%s': %s", x, errNotZero)
				}
				if e := p.v.remove(p.abs(x), p.now()); e != "" {
					return fail(std, "rmdir: '%s': %s", x, e)
				}
			}
			return 0
		},
		"cp": cmdCopy, "mv": cmdCopy, "ln": cmdCopy,
		"head": cmdHeadTail, "tail": cmdHeadTail,
		"grep": cmdGrep, "egrep": cmdGrep,
		"wc": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "")
			d, code := p.inputs("wc", files, std)
			l, w, n := bytes.Count(d, []byte("\n")), len(strings.Fields(string(d))), len(d)
			var out []string
			if has(f, "l") || len(f) == 0 {
				out = append(out, strconv.Itoa(l))
			}
			if has(f, "w") || len(f) == 0 {
				out = append(out, strconv.Itoa(w))
			}
			if has(f, "c", "m") || len(f) == 0 {
				out = append(out, strconv.Itoa(n))
			}
			_, _ = fmt.Fprintln(std.out, strings.Join(append(out, files...), " "))
			return code
		},
		"sort": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "kt")
			d, code := p.inputs("sort", files, std)
			l := lines(d)
			sort.SliceStable(l, func(i, j int) bool {
				if has(f, "n") {
					x, _ := strconv.ParseFloat(strings.Fields(l[i] + " 0")[0], 64)
					y, _ := strconv.ParseFloat(strings.Fields(l[j] + " 0")[0], 64)
					return x < y
				}
				return l[i] < l[j]
			})
			if has(f, "u") {
				l = slices.Compact(l)
			}
			if has(f, "r") {
				slices.Reverse(l)
			}
			for _, x := range l {
				_, _ = fmt.Fprintln(std.out, x)
			}
			return code
		},
		"uniq": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "")
			d, code := p.inputs("uniq", files, std)
			l := lines(d)
			for i := 0; i < len(l); {
				j := i
				for j < len(l) && l[j] == l[i] {
					j++
				}
				if has(f, "c") {
					_, _ = fmt.Fprintf(std.out, "%7d %s\n", j-i, l[i])
				} else {
					_, _ = fmt.Fprintln(std.out, l[i])
				}
				i = j
			}
			return code
		},
		"cut": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "dfc")
			d, code := p.inputs("cut", files, std)
			delim := f["d"]
			if delim == "" {
				delim = "\t"
			}
			for _, l := range lines(d) {
				parts := strings.Split(l, delim)
				if has(f, "c") {
					parts, delim = strings.Split(l, ""), ""
				} else if len(parts) == 1 {
					_, _ = fmt.Fprintln(std.out, l)
					continue
				}
				var out []string
				for _, r := range strings.Split(f["f"]+f["c"], ",") {
					lo, hi, isRange := strings.Cut(r, "-")
					from, _ := strconv.Atoi(lo)
					to, _ := strconv.Atoi(hi)
					if !isRange {
						to = from
					} else if hi == "" {
						to = len(parts)
					}
					for i := max(from, 1); i <= to && i <= len(parts); i++ {
						out = append(out, parts[i-1])
					}
				}
				_, _ = fmt.Fprintln(std.out, strings.Join(out, delim))
			}
			return code
		},
		"tr": func(p *process, a []string, std stdio) int {
			f, sets := opts(a, "")
			if len(sets) == 0 {
				return fail(std, "tr: missing operand")
			}
			s := string(p.readAll(std))
			from := []rune(trSet(sets[0]))
			var to []rune
			if len(sets) > 1 {
				to = []rune(trSet(sets[1]))
			}
			var b strings.Builder
			var prev rune
			for _, r := range s {
				i := slices.Index(from, r)
				switch {
				case i >= 0 && has(f, "d"):
				case i >= 0 && has(f, "s") && len(to) == 0:
					if r != prev {
						b.WriteRune(r)
					}
				case i >= 0 && len(to) > 0:
					b.WriteRune(to[min(i, len(to)-1)])
				default:
					b.WriteRune(r)
				}
				prev = r
			}
			_, _ = io.WriteString(std.out, b.String())
			return 0
		},
		"sed": cmdSed,
		"awk": cmdAwk,
		"seq": func(p *process, a []string, std stdio) int {
			n := []int{}
			for _, x := range a[1:] {
				v, err := strconv.Atoi(x)
				if err != nil {
					return fail(std, "seq: invalid number '%s'", x)
				}
				n = append(n, v)
			}
			lo, step, hi := 1, 1, 0
			switch len(n) {
			case 1:
				hi = n[0]
			case 2:
				lo, hi = n[0], n[1]
			case 3:
				lo, step, hi = n[0], n[1], n[2]
			default:
				return fail(std, "seq: missing operand")
			}
			for i, k := lo, 0; step != 0 && k < 10000 && (step > 0 && i <= hi || step < 0 && i >= hi); i, k = i+step, k+1 {
				_, _ = fmt.Fprintln(std.out, i)
			}
			return 0
		},
		"basename": func(p *process, a []string, std stdio) int {
			if len(a) < 2 {
				return fail(std, "basename: missing operand")
			}
			b := path.Base(a[1])
			if len(a) > 2 {
				b = strings.TrimSuffix(b, a[2])
			}
			_, _ = fmt.Fprintln(std.out, b)
			return 0
		},
		"dirname": func(p *process, a []string, std stdio) int {
			if len(a) > 1 {
				_, _ = fmt.Fprintln(std.out, path.Dir(a[1]))
			}
			return 0
		},
		"df": func(p *process, a []string, std stdio) int {
			_, _ = fmt.Fprintf(std.out, "%-24s %10s %9s %9s %4s %s\n", "Filesystem", "Size", "Used", "Available", "Use%", "Mounted on")
			_, _ = fmt.Fprintf(std.out, "%-24s %10s %9s %9s %4s %s\n", "overlay", "50.0G", "8.1G", "41.9G", "16%", "/")
			for _, m := range p.v.mounts[:len(p.v.mounts)-1] {
				_, _ = fmt.Fprintf(std.out, "%-24s %10s %9s %9s %4s %s\n", "/dev/vda1", "50.0G", "8.1G", "41.9G", "16%", m.path)
			}
			return 0
		},
		"mount": func(p *process, a []string, std stdio) int {
			_, _ = fmt.Fprintln(std.out, "overlay on / type overlay (rw,relatime)")
			for _, m := range p.v.mounts[:len(p.v.mounts)-1] {
				mode := "rw"
				if m.ro {
					mode = "ro"
				}
				_, _ = fmt.Fprintf(std.out, "/dev/vda1 on %s type ext4 (%s,relatime)\n", m.path, mode)
			}
			return 0
		},
		"uname": func(p *process, a []string, std stdio) int {
			f, _ := opts(a, "")
			n := p.node()
			kernel, arch := "6.10.14", "aarch64"
			if n != nil {
				kernel = n.Status.NodeInfo.KernelVersion
				if n.Status.NodeInfo.Architecture == "amd64" {
					arch = "x86_64"
				}
			}
			switch {
			case has(f, "a"):
				_, _ = fmt.Fprintf(std.out, "Linux %s %s #1 SMP %s GNU/Linux\n", podHostname(p.pod), kernel, arch)
			case has(f, "r"):
				_, _ = fmt.Fprintln(std.out, kernel)
			case has(f, "m"):
				_, _ = fmt.Fprintln(std.out, arch)
			case has(f, "n"):
				_, _ = fmt.Fprintln(std.out, podHostname(p.pod))
			default:
				_, _ = fmt.Fprintln(std.out, "Linux")
			}
			return 0
		},
		"nproc": func(p *process, _ []string, std stdio) int {
			if n := p.node(); n != nil {
				_, _ = fmt.Fprintln(std.out, n.Status.Capacity.Cpu().Value())
			}
			return 0
		},
		"chmod": func(p *process, a []string, std stdio) int {
			_, rest := opts(a, "")
			if len(rest) < 2 {
				return fail(std, "chmod: missing operand")
			}
			for _, f := range rest[1:] {
				full := p.abs(f)
				st := p.v.stat(full)
				if st == nil {
					return fail(std, "chmod: %s: %s", f, errNoEnt)
				}
				if st.Dir {
					continue
				}
				mode := st.Mode
				if m, err := strconv.ParseUint(rest[0], 8, 32); err == nil {
					mode = uint32(m)
				} else if strings.HasSuffix(rest[0], "+x") {
					mode |= 0o111
				}
				if e := p.v.chmod(full, mode, p.now()); e != "" {
					return fail(std, "chmod: %s: %s", f, e)
				}
			}
			return 0
		},
		"chown": func(p *process, a []string, std stdio) int {
			if p.v.uid != 0 {
				return fail(std, "chown: %s: Operation not permitted", a[len(a)-1])
			}
			return 0
		},
		"stat": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "c")
			for _, x := range files {
				st := p.v.stat(p.abs(x))
				if st == nil {
					return fail(std, "stat: can't stat '%s': %s", x, errNoEnt)
				}
				if c, ok := f["c"]; ok {
					_, _ = fmt.Fprintln(std.out, strings.NewReplacer("%a", strconv.FormatUint(uint64(st.Mode), 8), "%n", x, "%s", strconv.Itoa(len(st.Data)), "%A", modeString(st)).Replace(c))
					continue
				}
				_, _ = fmt.Fprintf(std.out, "  File: %s\n  Size: %d\nAccess: (%04o/%s)\n", x, len(st.Data), st.Mode, modeString(st))
			}
			return 0
		},
		"md5sum":    func(p *process, a []string, std stdio) int { return cmdHash(p, a, std, md5.New()) }, //nolint:gosec // see above
		"sha256sum": func(p *process, a []string, std stdio) int { return cmdHash(p, a, std, sha256.New()) },
		"base64": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "w")
			d, code := p.inputs("base64", files, std)
			if has(f, "d", "D", "--decode") {
				b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(d)), ""))
				if err != nil {
					return fail(std, "base64: invalid input")
				}
				_, _ = std.out.Write(b)
				return code
			}
			s := base64.StdEncoding.EncodeToString(d)
			for f["w"] != "0" && len(s) > 76 {
				_, _ = fmt.Fprintln(std.out, s[:76])
				s = s[76:]
			}
			_, _ = fmt.Fprintln(std.out, s)
			return code
		},
		"tee": func(p *process, a []string, std stdio) int {
			f, files := opts(a, "")
			d := p.readAll(std)
			_, _ = std.out.Write(d)
			for _, x := range files {
				if e := p.v.write(p.abs(x), d, has(f, "a"), p.now()); e != "" {
					return fail(std, "tee: %s: %s", x, e)
				}
			}
			return 0
		},
		"dd": func(p *process, a []string, std stdio) int {
			of, n := "", 512
			for _, x := range a[1:] {
				k, v, _ := strings.Cut(x, "=")
				switch k {
				case "of":
					of = v
				case "bs":
					q, _ := parseSize(v)
					n = int(q)
				case "count":
					c, _ := strconv.Atoi(v)
					n *= c
				}
			}
			if of != "" && of != "/dev/null" {
				// Only a small part is kept, big files are not simulated.
				if e := p.v.write(p.abs(of), make([]byte, min(n, 4096)), false, p.now()); e != "" {
					return fail(std, "dd: can't open '%s': %s", of, e)
				}
			}
			_, _ = fmt.Fprintf(std.err, "%d bytes copied\n", n)
			return 0
		},
		"which": cmdWhich,
		"yes": func(p *process, _ []string, _ stdio) int {
			p.endless, p.busy = p.main, true
			return 0
		},
		"readlink": func(p *process, a []string, std stdio) int {
			_, _ = fmt.Fprintln(std.out, p.abs(a[len(a)-1]))
			return 0
		},
		"du": func(p *process, a []string, std stdio) int {
			_, files := opts(a, "d")
			if len(files) == 0 {
				files = []string{"."}
			}
			for _, f := range files {
				_, _ = fmt.Fprintf(std.out, "4.0K\t%s\n", f)
			}
			return 0
		},
		"find": func(p *process, a []string, std stdio) int {
			root, pat, typ := ".", "", ""
			for i := 1; i < len(a); i++ {
				switch {
				case a[i] == "-name" && i+1 < len(a):
					i++
					pat = a[i]
				case a[i] == "-type" && i+1 < len(a):
					i++
					typ = a[i]
				case !strings.HasPrefix(a[i], "-"):
					root = a[i]
				}
			}
			if p.v.stat(p.abs(root)) == nil {
				return fail(std, "find: %s: %s", root, errNoEnt)
			}
			var walk func(shown, full string, depth int)
			walk = func(shown, full string, depth int) {
				st := p.v.stat(full)
				if st == nil || depth > 12 {
					return
				}
				m, _ := path.Match(pat, path.Base(full))
				if (pat == "" || m) && (typ == "" || (typ == "d") == st.Dir) {
					_, _ = fmt.Fprintln(std.out, shown)
				}
				if st.Dir {
					for _, n := range p.v.list(full) {
						walk(strings.TrimSuffix(shown, "/")+"/"+n, path.Join(full, n), depth+1)
					}
				}
			}
			walk(root, p.abs(root), 0)
			return 0
		},
		"xargs": func(p *process, a []string, std stdio) int {
			args := strings.Fields(string(p.readAll(std)))
			if len(a) == 1 {
				a = append(a, "echo")
			}
			return p.call(append(slices.Clone(a[1:]), args...), std)
		},
		"test": cmdTest, "[": cmdTest, "[[": cmdTest,
		"ps": func(p *process, _ []string, std stdio) int {
			main := strings.Join(slices.Concat(p.spec.Command, p.spec.Args), " ")
			if main == "" {
				main = profileOf(p.spec.Image).Main
			}
			_, name := p.user()
			if name == "" {
				name = strconv.FormatInt(p.v.uid, 10)
			}
			_, _ = fmt.Fprintf(std.out, "PID   USER     TIME  COMMAND\n    1 %-8s  0:00 %s\n   42 %-8s  0:00 ps\n", name, main, name)
			return 0
		},
		"kill": func(p *process, a []string, std stdio) int {
			if slices.Contains(a, "1") && !p.main {
				p.rt.Kill = p.spec.Name
			}
			return 0
		},
		"free": func(p *process, _ []string, std stdio) int {
			if n := p.node(); n != nil {
				kb := n.Status.Capacity.Memory().Value() / 1024
				_, _ = fmt.Fprintf(std.out, "%14s%12s%12s\nMem:%10d%12d%12d\n", "total", "used", "free", kb, kb/5, kb-kb/5)
			}
			return 0
		},
		"tar": cmdTar,
		"vi": func(_ *process, _ []string, std stdio) int {
			return fail(std, "vi: the simulated container has no full-screen editor; use echo, cat or sed")
		},
		"top":  func(p *process, a []string, std stdio) int { return commands["ps"](p, a, std) },
		"perl": cmdPerl,
		"stress": func(p *process, a []string, _ stdio) int {
			for i, x := range a {
				if x == "--vm-bytes" && i+1 < len(a) {
					if n, ok := parseSize(a[i+1]); ok {
						if lim, ok := p.spec.Resources.Limits[corev1.ResourceMemory]; ok && n > lim.Value() {
							p.off += time.Second
							p.oom = true
							return 137
						}
					}
				}
			}
			p.endless, p.busy = true, true
			return 0
		},
		"redis-cli": func(p *process, a []string, std stdio) int {
			_, rest := opts(a, "hpan")
			if len(rest) > 0 && strings.EqualFold(rest[0], "ping") {
				_, _ = fmt.Fprintln(std.out, "PONG")
				return 0
			}
			return fail(std, "redis-cli: only PING is supported by the simulated container")
		},
	}
	for name, fn := range netCommands {
		commands[name] = fn
	}
	for name, fn := range serverCommands {
		commands[name] = fn
	}
}

func (p *process) node() *corev1.Node {
	o, err := p.c.Store.Get(gvrNodes, "", p.pod.Spec.NodeName)
	if err != nil {
		return nil
	}
	return o.(*corev1.Node)
}

// envOrder lists PATH and HOSTNAME first, like a real container.
func envOrder(env map[string]string) []string {
	keys := sortedKeys(env)
	rank := func(k string) int {
		switch k {
		case "PATH":
			return 0
		case "HOSTNAME":
			return 1
		case "HOME":
			return 3
		}
		return 2
	}
	sort.SliceStable(keys, func(i, j int) bool { return rank(keys[i]) < rank(keys[j]) })
	return keys
}

func parseSize(s string) (int64, bool) {
	mult := int64(1)
	s = strings.TrimSuffix(strings.ToUpper(s), "B")
	for i, u := range []string{"K", "M", "G"} {
		if strings.HasSuffix(s, u) {
			s = s[:len(s)-1]
			mult = 1 << (10 * (i + 1))
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n * mult, err == nil
}

func trSet(s string) string {
	s = unescape(s)
	s = strings.NewReplacer("[:upper:]", "A-Z", "[:lower:]", "a-z", "[:digit:]", "0-9", "[:space:]", " \t\n").Replace(s)
	var b strings.Builder
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if i+2 < len(r) && r[i+1] == '-' && r[i+2] >= r[i] {
			for x := r[i]; x <= r[i+2]; x++ {
				b.WriteRune(x)
			}
			i += 2
			continue
		}
		b.WriteRune(r[i])
	}
	return b.String()
}

func cmdHash(p *process, a []string, std stdio, h hash.Hash) int {
	files := a[1:]
	if len(files) == 0 {
		files = []string{"-"}
	}
	for _, f := range files {
		d, code := p.inputs(a[0], []string{f}, std)
		if code != 0 {
			return code
		}
		h.Reset()
		_, _ = h.Write(d)
		_, _ = fmt.Fprintf(std.out, "%s  %s\n", hex.EncodeToString(h.Sum(nil)), f)
	}
	return 0
}

func cmdWhich(p *process, a []string, std stdio) int {
	code := 0
	for _, n := range a[1:] {
		if _, ok := commands[n]; ok && hasTool(profileOf(p.spec.Image), n) {
			_, _ = fmt.Fprintln(std.out, "/bin/"+n)
		} else {
			code = 1
		}
	}
	return code
}

// cmdShell is "sh -c SCRIPT", "sh FILE" or an interactive shell.
func cmdShell(p *process, a []string, std stdio) int {
	sub := p.child()
	defer func() { sub.exiting = false; p.adopt(sub) }()
	for i := 1; i < len(a); i++ {
		switch {
		case strings.HasPrefix(a[i], "-") && strings.HasSuffix(a[i], "c"):
			if i+1 >= len(a) {
				return fail(std, "sh: option requires an argument -- 'c'")
			}
			sub.args = append([]string{a[0]}, a[min(i+3, len(a)):]...)
			return sub.script(a[i+1], std)
		case strings.HasPrefix(a[i], "-"):
		default:
			f := p.v.stat(p.abs(a[i]))
			if f == nil || f.Dir {
				_, _ = fmt.Fprintf(std.err, "sh: can't open '%s': %s\n", a[i], errNoEnt)
				return 2
			}
			sub.args = a[i:]
			return sub.script(string(f.Data), std)
		}
	}
	if std.in == nil {
		p.needStdin, sub.needStdin = true, true
		return 0
	}
	return sub.interactive(std)
}

// interactive reads commands line by line.
func (p *process) interactive(std stdio) int {
	prompt := ""
	if p.tty() {
		prompt = "$ "
		if p.v.uid == 0 {
			prompt = "# "
		}
	}
	pending := ""
	for !p.exiting {
		if prompt != "" && pending == "" {
			_, _ = io.WriteString(std.out, p.cwd+" "+prompt)
		}
		line, err := std.in.ReadString('\n')
		pending += line
		if strings.TrimSpace(pending) == "" {
			pending = ""
		} else if n, perr := parseShell(pending); perr == nil || err != nil || !incomplete(perr) {
			pending = ""
			if perr != nil {
				_, _ = fmt.Fprintf(std.err, "sh: %s\n", perr)
				p.last = 2
			} else {
				p.last = p.run(n, std)
				p.steps, p.breaking, p.continued = 0, 0, false
			}
		}
		if err != nil {
			break
		}
	}
	return p.last
}

func incomplete(err error) bool {
	var se *syntaxError
	return errors.As(err, &se) && (strings.Contains(se.msg, "unterminated") || strings.Contains(se.msg, "end of file"))
}

func (p *process) tty() bool { return p.env["TERM"] != "" }

func cmdLs(p *process, a []string, std stdio) int {
	f, files := opts(a, "")
	if len(files) == 0 {
		files = []string{"."}
	}
	code := 0
	show := func(name string, st *File) {
		if !has(f, "l") {
			_, _ = fmt.Fprintln(std.out, name)
			return
		}
		t := st.Time
		if t.IsZero() {
			t = p.ct.StartedAt
		}
		size := len(st.Data)
		if st.Dir {
			size = 4096
		}
		_, _ = fmt.Fprintf(std.out, "%s    1 root     root      %8d %s %s\n", modeString(st), size, t.UTC().Format("Jan _2 15:04"), name)
	}
	for i, x := range files {
		full := p.abs(x)
		st := p.v.stat(full)
		if st == nil {
			code = fail(std, "ls: %s: %s", x, errNoEnt)
			continue
		}
		if !st.Dir || has(f, "d") {
			show(x, st)
			continue
		}
		if len(files) > 1 {
			if i > 0 {
				_, _ = fmt.Fprintln(std.out)
			}
			_, _ = fmt.Fprintf(std.out, "%s:\n", x)
		}
		names := p.v.list(full)
		if has(f, "l") {
			_, _ = fmt.Fprintf(std.out, "total %d\n", 4*len(names))
		}
		if has(f, "a") {
			show(".", &File{Dir: true, Mode: 0o755})
			show("..", &File{Dir: true, Mode: 0o755})
		}
		for _, n := range names {
			if strings.HasPrefix(n, ".") && !has(f, "a", "A") {
				continue
			}
			if c := p.v.stat(path.Join(full, n)); c != nil {
				show(n, c)
			}
		}
	}
	return code
}

func cmdCopy(p *process, a []string, std stdio) int {
	f, files := opts(a, "")
	if len(files) < 2 {
		return fail(std, "%s: missing file operand", a[0])
	}
	dst := p.abs(files[len(files)-1])
	dstDir := false
	if st := p.v.stat(dst); st != nil && st.Dir {
		dstDir = true
	}
	for _, s := range files[:len(files)-1] {
		src := p.abs(s)
		st := p.v.stat(src)
		if st == nil {
			return fail(std, "%s: can't stat '%s': %s", a[0], s, errNoEnt)
		}
		to := dst
		if dstDir {
			to = path.Join(dst, path.Base(src))
		}
		var cp func(from, to string, st *File) string
		cp = func(from, to string, st *File) string {
			if !st.Dir {
				return p.v.write(to, st.Data, false, p.now())
			}
			if e := p.v.mkdir(to, p.now()); e != "" && e != errExists {
				return e
			}
			for _, n := range p.v.list(from) {
				if c := p.v.stat(path.Join(from, n)); c != nil {
					if e := cp(path.Join(from, n), path.Join(to, n), c); e != "" {
						return e
					}
				}
			}
			return ""
		}
		if st.Dir && a[0] == "cp" && !has(f, "r", "R", "a") {
			return fail(std, "cp: omitting directory '%s'", s)
		}
		if e := cp(src, to, st); e != "" {
			return fail(std, "%s: can't create '%s': %s", a[0], to, e)
		}
		if a[0] == "mv" {
			if e := p.v.remove(src, p.now()); e != "" {
				return fail(std, "mv: can't remove '%s': %s", s, e)
			}
		}
	}
	return 0
}

func cmdHeadTail(p *process, a []string, std stdio) int {
	// "-5" means "-n 5".
	for i := 1; i < len(a); i++ {
		if len(a[i]) > 1 && a[i][0] == '-' && a[i][1] >= '0' && a[i][1] <= '9' {
			a = append(append(slices.Clone(a[:i]), "-n", a[i][1:]), a[i+1:]...)
		}
	}
	f, files := opts(a, "ncs")
	n := 10
	if v, ok := f["n"]; ok {
		n, _ = strconv.Atoi(strings.TrimPrefix(v, "-"))
	}
	if a[0] == "tail" && has(f, "f", "F") {
		if len(files) > 0 {
			name := p.abs(files[0])
			if name != "/dev/null" && p.v.stat(name) == nil && !has(f, "F") {
				return fail(std, "tail: can't open '%s': %s\ntail: no files", files[0], errNoEnt)
			}
			d, _ := p.v.read(name)
			l := lines(d)
			for _, x := range l[max(0, len(l)-n):] {
				_, _ = fmt.Fprintln(std.out, x)
			}
			p.follow = name
		}
		p.endless = p.main
		return 0
	}
	d, code := p.inputs(a[0], files, std)
	if v, ok := f["c"]; ok {
		c, _ := strconv.Atoi(v)
		if a[0] == "head" {
			_, _ = std.out.Write(d[:min(c, len(d))])
		} else {
			_, _ = std.out.Write(d[max(0, len(d)-c):])
		}
		return code
	}
	l := lines(d)
	if a[0] == "head" {
		l = l[:min(n, len(l))]
	} else if strings.HasPrefix(f["n"], "+") {
		l = l[min(max(n-1, 0), len(l)):]
	} else {
		l = l[max(0, len(l)-n):]
	}
	for _, x := range l {
		_, _ = fmt.Fprintln(std.out, x)
	}
	return code
}

func cmdGrep(p *process, a []string, std stdio) int {
	f, rest := opts(a, "eABCm")
	pat, ok := f["e"]
	if !ok {
		if len(rest) == 0 {
			return fail(std, "grep: missing pattern")
		}
		pat, rest = rest[0], rest[1:]
	}
	if has(f, "F") {
		pat = regexp.QuoteMeta(pat)
	} else if a[0] == "grep" && !has(f, "E") {
		// Basic regular expressions: \| \( \) are the operators.
		pat = strings.NewReplacer(`\|`, "|", `\(`, "(", `\)`, ")", "|", `\|`, "(", `\(`, ")", `\)`, "+", `\+`, `\+`, "+").Replace(pat)
	}
	if has(f, "w") {
		pat = `\b(?:` + pat + `)\b`
	}
	if has(f, "i") {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		_ = fail(std, "grep: bad regex '%s'", pat)
		return 2
	}
	var files []string
	for _, x := range rest {
		if st := p.v.stat(p.abs(x)); st != nil && st.Dir && has(f, "r", "R") {
			var walk func(d string)
			walk = func(d string) {
				for _, n := range p.v.list(d) {
					if s := p.v.stat(path.Join(d, n)); s != nil && s.Dir {
						walk(path.Join(d, n))
					} else {
						files = append(files, path.Join(d, n))
					}
				}
			}
			walk(p.abs(x))
		} else {
			files = append(files, x)
		}
	}
	if len(files) == 0 {
		files = []string{"-"}
	}
	found, code := 0, 0
	for _, file := range files {
		d, c := p.inputs("grep", []string{file}, std)
		if c != 0 {
			code = 2
			continue
		}
		hits := 0
		for i, l := range lines(d) {
			if re.MatchString(l) == has(f, "v") {
				continue
			}
			hits++
			if has(f, "q", "c", "l") {
				continue
			}
			prefix := ""
			if len(files) > 1 || has(f, "r", "R", "H") && file != "-" {
				prefix = file + ":"
			}
			if has(f, "n") {
				prefix += strconv.Itoa(i+1) + ":"
			}
			if has(f, "o") {
				l = re.FindString(l)
			}
			_, _ = fmt.Fprintln(std.out, prefix+l)
		}
		if has(f, "c") {
			_, _ = fmt.Fprintln(std.out, hits)
		}
		if has(f, "l") && hits > 0 {
			_, _ = fmt.Fprintln(std.out, file)
		}
		found += hits
	}
	if code != 0 {
		return code
	}
	return b2i(found == 0)
}

var sedSub = regexp.MustCompile(`^s(.)(.*)$`)

func cmdSed(p *process, a []string, std stdio) int {
	f, rest := opts(a, "e")
	expr, ok := f["e"]
	if !ok {
		if len(rest) == 0 {
			return fail(std, "sed: missing expression")
		}
		expr, rest = rest[0], rest[1:]
	}
	type step func(i int, l string) (out string, print, del bool)
	var steps []step
	for _, e := range strings.Split(expr, ";") {
		e = strings.TrimSpace(e)
		if m := sedSub.FindStringSubmatch(e); m != nil {
			parts := strings.Split(m[2], m[1])
			if len(parts) != 3 {
				return fail(std, "sed: unmatched '%s'", m[1])
			}
			pat := parts[0]
			if !has(f, "E", "r") {
				pat = strings.NewReplacer(`\(`, "(", `\)`, ")", "(", `\(`, ")", `\)`, "+", `\+`).Replace(pat)
			}
			re, err := regexp.Compile(pat)
			if err != nil {
				return fail(std, "sed: bad regex '%s'", parts[0])
			}
			repl := regexp.MustCompile(`\\(\d)`).ReplaceAllString(strings.ReplaceAll(strings.ReplaceAll(parts[1], "$", "$$"), "&", "${0}"), "$${$1}")
			steps = append(steps, func(_ int, l string) (string, bool, bool) {
				if strings.Contains(parts[2], "g") {
					return re.ReplaceAllString(l, repl), strings.Contains(parts[2], "p"), false
				}
				loc := re.FindStringSubmatchIndex(l)
				if loc == nil {
					return l, false, false
				}
				return l[:loc[0]] + string(re.ExpandString(nil, repl, l, loc)) + l[loc[1]:], strings.Contains(parts[2], "p"), false
			})
			continue
		}
		m := regexp.MustCompile(`^(?:(\d+)(?:,(\d+|\$))?|/(.*)/)([pd])$`).FindStringSubmatch(e)
		if m == nil {
			return fail(std, "sed: %q is not supported by the simulated container", e)
		}
		steps = append(steps, func(i int, l string) (string, bool, bool) {
			hit := false
			if m[3] != "" {
				hit = regexp.MustCompile(m[3]).MatchString(l)
			} else {
				lo, _ := strconv.Atoi(m[1])
				hi := lo
				if m[2] == "$" {
					hi = 1 << 30
				} else if m[2] != "" {
					hi, _ = strconv.Atoi(m[2])
				}
				hit = i+1 >= lo && i+1 <= hi
			}
			return l, hit && m[4] == "p", hit && m[4] == "d"
		})
	}
	d, code := p.inputs("sed", rest, std)
	var b strings.Builder
	for i, l := range lines(d) {
		gone := false
		for _, s := range steps {
			var pr, del bool
			if l, pr, del = s(i, l); del {
				gone = true
				break
			}
			if pr {
				b.WriteString(l + "\n")
			}
		}
		if !gone && !has(f, "n") {
			b.WriteString(l + "\n")
		}
	}
	if has(f, "i") && len(rest) == 1 {
		if e := p.v.write(p.abs(rest[0]), []byte(b.String()), false, p.now()); e != "" {
			return fail(std, "sed: %s: %s", rest[0], e)
		}
		return code
	}
	_, _ = io.WriteString(std.out, b.String())
	return code
}

// cmdAwk supports the common '{print $1, $NF}' with an optional /regexp/.
func cmdAwk(p *process, a []string, std stdio) int {
	f, rest := opts(a, "Fv")
	if len(rest) == 0 {
		return fail(std, "awk: missing program")
	}
	m := regexp.MustCompile(`^\s*(?:/(.*)/)?\s*(?:NR==(\d+))?\s*\{\s*print\s*(.*?)\s*\}\s*$`).FindStringSubmatch(rest[0])
	if m == nil {
		return fail(std, "awk: only '{print $N}' programs are supported by the simulated container")
	}
	d, code := p.inputs("awk", rest[1:], std)
	for i, l := range lines(d) {
		if m[1] != "" && !regexp.MustCompile(m[1]).MatchString(l) || m[2] != "" && m[2] != strconv.Itoa(i+1) {
			continue
		}
		fields := strings.Fields(l)
		if s := f["F"]; s != "" {
			fields = strings.Split(l, s)
		}
		var out []string
		for _, e := range strings.Split(m[3], ",") {
			e = strings.TrimSpace(e)
			switch {
			case e == "" || e == "$0":
				out = append(out, l)
			case e == "$NF":
				out = append(out, fields[max(0, len(fields)-1):]...)
			case strings.HasPrefix(e, "$"):
				n, _ := strconv.Atoi(e[1:])
				if n >= 1 && n <= len(fields) {
					out = append(out, fields[n-1])
				} else {
					out = append(out, "")
				}
			default:
				out = append(out, strings.Trim(e, `"`))
			}
		}
		_, _ = fmt.Fprintln(std.out, strings.Join(out, " "))
	}
	return code
}

func cmdTest(p *process, a []string, std stdio) int {
	p.waits = true
	a = a[1:]
	if n := len(a); n > 0 && (a[n-1] == "]" || a[n-1] == "]]") {
		a = a[:n-1]
	}
	var eval func(a []string) bool
	eval = func(a []string) bool {
		for i, x := range a {
			if x == "-o" || x == "||" {
				return eval(a[:i]) || eval(a[i+1:])
			}
		}
		for i, x := range a {
			if x == "-a" || x == "&&" {
				return eval(a[:i]) && eval(a[i+1:])
			}
		}
		if len(a) > 0 && a[0] == "!" {
			return !eval(a[1:])
		}
		num := func(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }
		switch len(a) {
		case 0:
			return false
		case 1:
			return a[0] != ""
		case 2:
			st := p.v.stat(p.abs(a[1]))
			switch a[0] {
			case "-z":
				return a[1] == ""
			case "-n":
				return a[1] != ""
			case "-e":
				return st != nil
			case "-f":
				return st != nil && !st.Dir
			case "-d":
				return st != nil && st.Dir
			case "-s":
				return st != nil && len(st.Data) > 0
			case "-r", "-w", "-x":
				return st != nil
			}
			return false
		}
		switch a[1] {
		case "=", "==":
			return a[0] == a[2]
		case "!=":
			return a[0] != a[2]
		case "-eq":
			return num(a[0]) == num(a[2])
		case "-ne":
			return num(a[0]) != num(a[2])
		case "-lt":
			return num(a[0]) < num(a[2])
		case "-le":
			return num(a[0]) <= num(a[2])
		case "-gt":
			return num(a[0]) > num(a[2])
		case "-ge":
			return num(a[0]) >= num(a[2])
		}
		return false
	}
	return b2i(!eval(a))
}

// cmdPerl only knows the pi one-liner of the Kubernetes Job documentation.
func cmdPerl(p *process, a []string, std stdio) int {
	m := regexp.MustCompile(`bpi\((\d+)\)`).FindStringSubmatch(strings.Join(a, " "))
	if m == nil {
		return fail(std, "perl: only 'print bpi(N)' is supported by the simulated container")
	}
	n, _ := strconv.Atoi(m[1])
	n = min(n, 5000)
	// Machin: pi = 16 atan(1/5) - 4 atan(1/239)
	one := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n+10)), nil)
	atan := func(x int64) *big.Int {
		sum, term := new(big.Int), new(big.Int).Div(one, big.NewInt(x))
		for k := int64(0); term.Sign() != 0; k++ {
			t := new(big.Int).Div(term, big.NewInt(2*k+1))
			if k%2 == 0 {
				sum.Add(sum, t)
			} else {
				sum.Sub(sum, t)
			}
			term.Div(term, big.NewInt(x*x))
		}
		return sum
	}
	pi := new(big.Int).Sub(new(big.Int).Mul(big.NewInt(16), atan(5)), new(big.Int).Mul(big.NewInt(4), atan(239)))
	s := pi.String()[:n]
	p.off += 5 * time.Second
	_, _ = fmt.Fprint(std.out, "3."+s[1:])
	if strings.Contains(a[1], "l") || slices.ContainsFunc(a, func(x string) bool { return x == "-wle" || x == "-le" }) {
		_, _ = fmt.Fprintln(std.out)
	}
	return 0
}

// env returns the process environment a container starts with.
func containerEnv(pod *corev1.Pod, spec *corev1.Container, env map[string]string, tty bool) map[string]string {
	out := map[string]string{"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOSTNAME": podHostname(pod), "HOME": "/root"}
	for k, v := range profileOf(spec.Image).Env {
		out[k] = v
	}
	for k, v := range env {
		out[k] = v
	}
	if tty {
		out["TERM"] = "xterm"
	}
	return out
}

func (c *Cluster) newProcess(pod *corev1.Pod, rt *podRT, ct *ctrRT, spec *corev1.Container, env map[string]string, tty bool) *process {
	p := &process{c: c, pod: pod, rt: rt, ct: ct, spec: spec, v: c.containerView(pod, rt, ct, spec), vars: map[string]string{}, cwd: "/", start: c.Clock.Now(), tick: new(time.Duration), args: []string{"sh"}}
	p.env = containerEnv(pod, spec, env, tty)
	if spec.WorkingDir != "" {
		p.cwd = spec.WorkingDir
	} else if d := profileOf(spec.Image).Dir; d != "" {
		p.cwd = d
	}
	return p
}

// canExec checks whether a program exists in the image, like execve.
func (p *process) canExec(name string) bool {
	prof := profileOf(p.spec.Image)
	if _, ok := commands[path.Base(name)]; ok && hasTool(prof, path.Base(name)) {
		return true
	}
	if slices.Contains(prof.Entry, path.Base(name)) || prof == defaultProfile {
		return true
	}
	if strings.Contains(name, "/") {
		f := p.v.stat(p.abs(name))
		return f != nil && !f.Dir
	}
	return false
}

type lineWriter struct {
	p    *process
	part string
	out  *[]logLine
}

func (w *lineWriter) Write(b []byte) (int, error) {
	s := w.part + string(b)
	for {
		l, rest, ok := strings.Cut(s, "\n")
		if !ok {
			break
		}
		w.add(l)
		s = rest
	}
	w.part = s
	return len(b), nil
}

func (w *lineWriter) add(l string) {
	if len(*w.out) >= maxLogLines {
		w.p.endless = true
		return
	}
	*w.out = append(*w.out, logLine{At: w.p.start.Add(max(w.p.off, *w.p.tick)), Text: l})
}

func (w *lineWriter) flush() {
	if w.part != "" {
		w.add(w.part)
		w.part = ""
	}
}
