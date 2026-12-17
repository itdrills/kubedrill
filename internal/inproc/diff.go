package inproc

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/kubectl/pkg/cmd/diff"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/utils/exec"
)

// replaceDiff lets "kubectl diff" compare in this process: kubectl itself
// always starts an external program, which does not exist in a browser.
func replaceDiff(root *cobra.Command, flags *genericclioptions.ConfigFlags, streams genericiooptions.IOStreams) {
	for _, old := range root.Commands() {
		if old.Name() != "diff" {
			continue
		}
		old.Run = func(cmd *cobra.Command, args []string) {
			f := cmdutil.NewFactory(cmdutil.NewMatchVersionFlags(flags))
			o := diff.NewDiffOptions(streams)
			o.Diff.Exec = diffExec{}
			get := func(name string) bool { return cmdutil.GetFlagBool(cmd, name) }
			o.ShowManagedFields, o.ShowSecrets = get("show-managed-fields"), get("show-secrets")
			o.Concurrency = cmdutil.GetFlagInt(cmd, "concurrency")
			o.FieldManager = cmdutil.GetFlagString(cmd, "field-manager")
			o.Selector = cmdutil.GetFlagString(cmd, "selector")
			o.FilenameOptions.Filenames, _ = cmd.Flags().GetStringSlice("filename")
			o.FilenameOptions.Kustomize, _ = cmd.Flags().GetString("kustomize")
			o.FilenameOptions.Recursive = get("recursive")
			cmdutil.CheckDiffErr(o.Complete(f, cmd, args))
			cmdutil.CheckDiffErr(o.Validate())
			if err := o.Run(); err != nil {
				if e, ok := err.(exec.ExitError); ok && e.ExitStatus() <= 1 {
					cmdutil.CheckErr(cmdutil.ErrExit)
				}
				cmdutil.CheckDiffErr(err)
			}
		}
	}
}

// diffExec runs "diff -u -N FROM TO" without a process.
type diffExec struct{ exec.Interface }

type diffCmd struct {
	exec.Cmd
	name string
	args []string
	out  io.Writer
}

func (diffExec) Command(name string, args ...string) exec.Cmd {
	return &diffCmd{name: name, args: args, out: io.Discard}
}

func (c *diffCmd) SetStdout(w io.Writer) { c.out = w }
func (c *diffCmd) SetStderr(io.Writer)   {}

func (c *diffCmd) Run() error {
	if len(c.args) < 2 {
		return fmt.Errorf("%s: missing operand", c.name)
	}
	from, to := c.args[len(c.args)-2], c.args[len(c.args)-1]
	names := map[string]bool{}
	for _, dir := range []string{from, to} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			names[e.Name()] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	changed := false
	for _, n := range sorted {
		a, b := filepath.Join(from, n), filepath.Join(to, n)
		left, leftTime := readDiff(a)
		right, rightTime := readDiff(b)
		text, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: left, B: right, FromFile: a, ToFile: b, FromDate: leftTime, ToDate: rightTime, Context: 3})
		if err != nil {
			return err
		}
		if text != "" {
			changed = true
			if _, err := fmt.Fprintf(c.out, "diff -u -N %s %s\n%s", a, b, text); err != nil {
				return err
			}
		}
	}
	if changed {
		return exec.CodeExitError{Err: fmt.Errorf("exit status 1"), Code: 1}
	}
	return nil
}

// readDiff returns the lines of a file; a missing file counts as empty (-N).
func readDiff(path string) ([]string, string) {
	b, err := os.ReadFile(path) //nolint:gosec // files written by kubectl
	t := time.Unix(0, 0)
	if fi, serr := os.Stat(path); err == nil && serr == nil {
		t = fi.ModTime()
	}
	if len(b) == 0 {
		return nil, t.Format("2006-01-02 15:04:05.000000000 -0700")
	}
	lines := strings.SplitAfter(string(b), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, t.Format("2006-01-02 15:04:05.000000000 -0700")
}
