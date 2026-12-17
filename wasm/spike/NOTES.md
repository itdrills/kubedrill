# Spike: real kubectl + simulated cluster as WebAssembly (2026-12-17)

Measured on an Apple silicon Mac with Node 26: 127 MB raw, 20.6 MB gzip -9, 12.3 MB brotli -q 11, ready after 345 ms,
commands 2-170 ms, 144 MB memory. Not measured in a browser or on a phone yet.

Build: patched copies of two modules, used only through an alternate go.mod (`-modfile`, see wasm.mod):
- github.com/moby/term: overlay/term.go.txt as term_unix.go, overlay/empty_term.go.txt as termios_unix.go and termios_nonbsd.go
- k8s.io/kubectl: overlay/umask.go.txt, overlay/interrupt.go.txt, overlay/resizeevents.go.txt;
  pkg/cmd/plugin.go: syscall.Exec replaced by an error, import "syscall" removed
GOOS=js GOARCH=wasm go build -modfile wasm.mod -trimpath -ldflags="-s -w" ./cmd/kubedrill-wasm

Missing: Roles, Jobs, auth can-i, top, exec, diff (needs an external program), kubeconfig contexts.
