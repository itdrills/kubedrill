package exam

import (
	"errors"
	"fmt"
	"strings"
)

// Setup commands lead from the starting world to the start of a round, for
// example a rollout history. They come with the downloaded package, so they
// are restricted: a plain kubectl command (no shell), only subcommands that
// change objects in the simulated cluster, and no option that reads local
// files, changes the target cluster or the identity.

var setupVerbs = map[string]bool{
	"annotate": true, "autoscale": true, "cordon": true, "create": true, "delete": true, "drain": true,
	"expose": true, "label": true, "patch": true, "rollout": true, "scale": true, "set": true,
	"taint": true, "uncordon": true,
}

// forbiddenSetupFlags read files or redirect kubectl elsewhere.
var forbiddenSetupFlags = []string{
	"-f", "--filename", "-k", "--kustomize", "--patch-file", "--from-file", "--from-env-file", "--env-file",
	"--kubeconfig", "--context", "--cluster", "--server", "-s", "--user", "--token", "--as", "--as-group", "--as-uid",
	"--certificate-authority", "--client-certificate", "--client-key", "--username", "--password",
	"--cache-dir", "--tls-server-name", "--insecure-skip-tls-verify", "--profile", "--profile-output",
	"--template", "--log-file", "--log-dir", "--edit", "-e",
}

// SetupArgs splits one setup command into the arguments after "kubectl".
func SetupArgs(command string) ([]string, error) {
	if len(command) > 2000 {
		return nil, errors.New("command too long")
	}
	words, err := splitWords(command)
	if err != nil {
		return nil, fmt.Errorf("%q: %w", command, err)
	}
	if len(words) < 2 || words[0] != "kubectl" {
		return nil, fmt.Errorf("%q: not a kubectl command", command)
	}
	args := words[1:]
	if !setupVerbs[args[0]] {
		return nil, fmt.Errorf("%q: kubectl %s is not allowed in setup", command, args[0])
	}
	for _, a := range args {
		for _, f := range forbiddenSetupFlags {
			if a == f || strings.HasPrefix(a, f+"=") || (len(f) == 2 && strings.HasPrefix(a, f) && !strings.HasPrefix(a, "--")) {
				return nil, fmt.Errorf("%q: option %s is not allowed in setup", command, f)
			}
		}
		if strings.HasPrefix(a, "-") && strings.Contains(a, "@") {
			return nil, fmt.Errorf("%q: file references are not allowed in setup", command)
		}
	}
	return args, nil
}

// splitWords splits like a shell, but only knows words, single and double
// quotes; anything with shell meaning is rejected.
func splitWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	quote := rune(0)
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			if quote == '"' && strings.ContainsRune("$`\\", r) {
				return nil, fmt.Errorf("character %q is not allowed", r)
			}
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case strings.ContainsRune("|&;<>()$`\\*?[]{}~#!\n\r", r) || r < 0x20:
			return nil, fmt.Errorf("character %q is not allowed (no shell)", r)
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
