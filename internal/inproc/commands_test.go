package inproc

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var updateDocs = flag.Bool("update", false, "rewrite docs/kubectl-coverage.md from the results")

const coverageDoc = "../../docs/kubectl-coverage.md"

// command is one line of testdata/commands.txt with its expectations.
type command struct {
	group, line string
	code        int
	match       []*regexp.Regexp
	unsupported string
	wait        time.Duration
	interrupt   time.Duration
}

func loadCommands(t *testing.T) []command {
	t.Helper()
	b, err := os.ReadFile("testdata/commands.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out []command
	group := ""
	wait := time.Duration(0)
	for i, l := range strings.Split(string(b), "\n") {
		if l == "" || strings.HasPrefix(l, "# ") {
			continue
		}
		kind, rest, _ := strings.Cut(l, " ")
		if kind == "##" {
			group = rest
			continue
		}
		if kind == "$" {
			out = append(out, command{group: group, line: rest, wait: wait})
			wait = 0
			continue
		}
		if kind == "%" { // pause in milliseconds before the next command
			ms, err := strconv.Atoi(rest)
			if err != nil {
				t.Fatalf("commands.txt:%d: %v", i+1, err)
			}
			wait = time.Duration(ms) * time.Millisecond
			continue
		}
		c := &out[len(out)-1]
		switch kind {
		case "?":
			if c.code, err = strconv.Atoi(rest); err != nil {
				t.Fatalf("commands.txt:%d: %v", i+1, err)
			}
		case ">":
			c.match = append(c.match, regexp.MustCompile("(?m)"+rest))
		case "!": // press Ctrl+C after this time in milliseconds
			ms, err := strconv.Atoi(rest)
			if err != nil {
				t.Fatalf("commands.txt:%d: %v", i+1, err)
			}
			c.interrupt = time.Duration(ms) * time.Millisecond
		case "~":
			c.unsupported = rest
		default:
			t.Fatalf("commands.txt:%d: unknown line %q", i+1, l)
		}
	}
	return out
}

// words splits a command line like a shell (quotes only, no expansion).
func words(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	in := false
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

// setupDir creates a working directory with the manifests, keys and a fake
// editor and makes it the current directory.
func setupDir(t *testing.T) string {
	t.Helper()
	src, err := filepath.Abs("testdata/files")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "jane", Organization: []string{"dev"}}}, key)
	must(err)
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr})
	y, err := os.ReadFile(filepath.Join(dir, "csr.yaml"))
	must(err)
	must(os.WriteFile(filepath.Join(dir, "csr.yaml"), bytes.ReplaceAll(y, []byte("@CSR@"), []byte(base64.StdEncoding.EncodeToString(csrPEM))), 0o600))
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "web.local"}, NotAfter: time.Now().Add(time.Hour)}
	crt, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	must(err)
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	must(err)
	must(os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: crt}), 0o600))
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
	must(os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600))
	must(os.WriteFile(filepath.Join(dir, "jane.key"), keyPEM, 0o600))
	// The fake editor adds a label to the edited object.
	must(os.WriteFile(filepath.Join(dir, "editor.sh"), []byte("#!/bin/sh\nsed 's/^  name: shop$/  name: shop\\\n  labels: {edited: \"yes\"}/' \"$1\" > \"$1.new\" && mv \"$1.new\" \"$1\"\n"), 0o700)) //nolint:gosec // test editor must be executable
	t.Setenv("EDITOR", filepath.Join(dir, "editor.sh"))
	t.Setenv("HOME", dir)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "kubeconfig"))
	t.Chdir(dir)
	return dir
}

// TestKubectlCommands runs the command list against one simulated cluster per
// group and fails when a command marked as supported does not behave, or when
// a command marked as unsupported starts to work.
func TestKubectlCommands(t *testing.T) {
	if raceEnabled {
		t.Skip("kubectl itself has data races (drain) and logs a note in race builds")
	}
	docPath, _ := filepath.Abs(coverageDoc)
	cmds := loadCommands(t)
	type result struct {
		command
		ok bool
	}
	var results []result
	ok := 0
	for i := 0; i < len(cmds); {
		group := cmds[i].group
		j := i
		for j < len(cmds) && cmds[j].group == group {
			j++
		}
		t.Run(group, func(t *testing.T) {
			dir := setupDir(t)
			run := startCluster(t)
			for _, c := range cmds[i:j] {
				time.Sleep(c.wait)
				line, file, _ := strings.Cut(c.line, " < ")
				var in []byte
				if file != "" {
					in, _ = os.ReadFile(filepath.Join(dir, file))
				}
				args := words(line)[1:]
				limit := 20 * time.Second
				if c.interrupt > 0 {
					limit = c.interrupt
				}
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				var buf bytes.Buffer
				start := time.Now()
				code := run(ctx, args, bytes.NewReader(in), &buf)
				cancel()
				out := buf.String()
				good := code == c.code
				for _, m := range c.match {
					good = good && m.MatchString(out)
				}
				if testing.Verbose() {
					t.Logf("$ %s  [exit %d, %v]\n%s", c.line, code, time.Since(start).Round(time.Millisecond), out)
				}
				if good && c.unsupported == "" || !good && c.unsupported != "" {
					// as expected
				} else if good {
					t.Errorf("$ %s\nmarked unsupported but works now", c.line)
				} else {
					t.Errorf("$ %s\nexit %d, want %d; want match %v; output:\n%s", c.line, code, c.code, c.match, out)
				}
				if good {
					ok++
				}
				results = append(results, result{c, good})
				// What the exercise text tells the learner to do by hand.
				if strings.Contains(line, "certificate approve jane") {
					crt := &bytes.Buffer{}
					run(context.Background(), words("get csr jane -o jsonpath={.status.certificate}"), nil, crt)
					if dec, err := base64.StdEncoding.DecodeString(crt.String()); err == nil {
						_ = os.WriteFile("jane.crt", dec, 0o600)
					}
				}
			}
		})
		i = j
	}
	t.Logf("coverage: %d of %d commands behave as expected", ok, len(cmds))
	if !*updateDocs {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# kubectl coverage\n\nGenerated by `go test ./internal/inproc -run TestKubectlCommands -update` from\n[commands.txt](../internal/inproc/testdata/commands.txt): the real kubectl runs each\ncommand against the simulator; exit code and output are checked.\n\n**%d of %d commands behave as expected.**\n", ok, len(cmds))
	group := ""
	for _, r := range results {
		if r.group != group {
			group = r.group
			fmt.Fprintf(&b, "\n## %s\n\n| Command | Exit | Result |\n|---|---|---|\n", group)
		}
		res := "supported"
		if !r.ok {
			res = "**not supported**"
			if r.unsupported != "" {
				res += ": " + r.unsupported
			}
		}
		fmt.Fprintf(&b, "| `%s` | %d | %s |\n", strings.ReplaceAll(r.line, "|", "\\|"), r.code, res)
	}
	if err := os.WriteFile(docPath, []byte(b.String()), 0o644); err != nil { //nolint:gosec // documentation
		t.Fatal(err)
	}
}
