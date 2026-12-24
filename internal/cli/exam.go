package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/itdrills/kubedrill/internal/brand"
	"github.com/itdrills/kubedrill/internal/daemon"
	"github.com/itdrills/kubedrill/internal/exam"
)

// examOpts are the options shared by the exam commands.
type examOpts struct {
	lang   string
	source string
}

// language resolves --lang, then $LANG; anything but German is English.
func (o *examOpts) language() (string, error) {
	switch o.lang {
	case "de", "en":
		return o.lang, nil
	case "":
		if strings.HasPrefix(strings.ToLower(os.Getenv("LANG")), "de") {
			return "de", nil
		}
		return "en", nil
	}
	return "", fmt.Errorf("--lang %q: use de or en", o.lang)
}

// tr picks the English or German text.
func tr(lang, en, de string) string {
	if lang == "de" {
		return de
	}
	return en
}

func (a *app) examSource(o *examOpts) (*exam.Source, error) {
	return exam.NewSource(o.source, filepath.Join(a.home.Dir, "exams"), brand.Binary+"/"+Version)
}

// examDir is where the files of a round live; "~/" in the tasks means it.
func (a *app) examDir() string { return filepath.Join(a.home.Dir, "exam", "home") }

func (a *app) examCmd() *cobra.Command {
	o := &examOpts{}
	cmd := &cobra.Command{
		Use:   "exam",
		Short: "Timed practice exams (CKAD, CKA): list, start, tasks, task, status, submit, stop",
		Long: `Timed practice exams like CKAD and CKA, graded locally by rules.

The tasks are downloaded from ITDrills (` + exam.DefaultSource + `) and cached, so a
round also starts offline after the first time. You solve them with the real
kubectl against the simulator. The result is only shown here and never
uploaded: it is practice, not proof of a skill.`,
	}
	cmd.PersistentFlags().StringVar(&o.lang, "lang", "", "language of the tasks: de or en (default from $LANG)")
	cmd.PersistentFlags().StringVar(&o.source, "source", "", "where the tasks come from (default "+exam.DefaultSource+", env "+exam.SourceEnv+")")
	cmd.AddCommand(a.examListCmd(o), a.examStartCmd(o), a.examTasksCmd(o), a.examTaskCmd(o), a.examStatusCmd(o), a.examSubmitCmd(o), a.examStopCmd(o))
	return cmd
}

func (a *app) examListCmd(o *examOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the available practice exams",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lang, err := o.language()
			if err != nil {
				return err
			}
			src, err := a.examSource(o)
			if err != nil {
				return err
			}
			ix, offline, err := src.Index(cmd.Context())
			if err != nil {
				return err
			}
			if offline != nil {
				a.eprintf("%s\n", tr(lang, "Offline: showing the list from the last download ("+offline.Error()+").", "Offline: Liste vom letzten Download ("+offline.Error()+")."))
			}
			tw := tabwriter.NewWriter(a.out, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, tr(lang, "ID\tTITLE", "ID\tTITEL"))
			for _, e := range ix.Exams {
				_, _ = fmt.Fprintf(tw, "%s\t%s\n", e.ID, e.Title.In(lang))
			}
			_ = tw.Flush()
			a.printf("\n%s\n", tr(lang, "Start one with `"+brand.Binary+" exam start <id>`.", "Starten mit `"+brand.Binary+" exam start <id>`."))
			return nil
		},
	}
}

func (a *app) examStartCmd(o *examOpts) *cobra.Command {
	var scope string
	cmd := &cobra.Command{
		Use:   "start <id>",
		Short: "Start a round: load the tasks, replace the simulated cluster by the exam cluster, start the clock",
		Long: `Start a round of a practice exam.

The simulated cluster is replaced by the starting state of the exam; your
current cluster is restored by ` + "`" + brand.Binary + ` exam stop` + "`" + `. The clock runs in real time:
the sum of the minutes of the chosen tasks. Files of the tasks are written
to an exam directory; "~/" in the tasks means this directory.`,
		Example: "  " + brand.Binary + " exam start ckad\n  " + brand.Binary + " exam start cka --tasks short --lang de",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lang, err := o.language()
			if err != nil {
				return err
			}
			si, err := a.server()
			if err != nil {
				return err
			}
			src, err := a.examSource(o)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			e, offline, err := src.Package(ctx, args[0])
			if err != nil {
				return err
			}
			if offline != nil {
				a.eprintf("%s\n", tr(lang, "Offline: using the tasks from the last download ("+offline.Error()+").", "Offline: Aufgaben vom letzten Download ("+offline.Error()+")."))
			}
			if err := needsUpdate(e, lang); err != nil {
				return err
			}
			tasks, err := exam.Pick(e, scope, nil)
			if err != nil {
				return err
			}
			minutes := exam.Minutes(e, tasks)
			dir := a.examDir()
			if err := writeExamFiles(dir, e.Files); err != nil {
				return err
			}
			req := daemon.ExamStartRequest{Exam: e.ID, Version: e.Version, World: e.World, ClusterAge: e.ClusterAge, Setup: e.Setup,
				Tasks: tasks, EndsAt: time.Now().Add(time.Duration(minutes) * time.Minute), Dir: dir}
			var r exam.Round
			if err := a.examCall("POST", "/exam/start", req, &r); err != nil {
				return err
			}
			code := strings.ToUpper(e.ID)
			a.printf("%s\n", tr(lang,
				fmt.Sprintf("%s practice exam started: %d tasks, %d points, %s.", code, len(tasks), points(e, tasks), exam.Clock(time.Duration(minutes)*time.Minute)),
				fmt.Sprintf("%s-Übung gestartet: %d Aufgaben, %d Punkte, %s.", code, len(tasks), points(e, tasks), exam.Clock(time.Duration(minutes)*time.Minute))))
			a.printf("%s\n\n", tr(lang, fmt.Sprintf("Target: %d %%. The clock runs in real time until %s.", e.Target, r.EndsAt.Local().Format("15:04")),
				fmt.Sprintf("Zielwert: %d %%. Die Uhr läuft in Echtzeit bis %s Uhr.", e.Target, r.EndsAt.Local().Format("15:04"))))
			a.printf("%s\n  cd %s\n\n", tr(lang, "Your exam directory (\"~/\" in the tasks):", "Dein Prüfungsverzeichnis (\"~/\" in den Aufgaben):"), shellQuote(dir))
			a.printf("%s\n", tr(lang, "Work with the real kubectl:", "Arbeite mit dem echten kubectl:"))
			a.printf("  kubectl --context %s get pods -A\n\n", brand.ContextName)
			a.printf("  %s exam tasks      %s\n", brand.Binary, tr(lang, "overview and time left", "Übersicht und Restzeit"))
			a.printf("  %s exam task 1     %s\n", brand.Binary, tr(lang, "the first task (--hint shows a hint)", "die erste Aufgabe (--hint zeigt einen Hinweis)"))
			a.printf("  %s exam submit     %s\n", brand.Binary, tr(lang, "grade the round", "Runde auswerten"))
			a.contextNotice(si)
			return nil
		},
	}
	cmd.Flags().StringVar(&scope, "tasks", "all", "which tasks: all, short (4 tasks), a number, or the id of an area")
	return cmd
}

func (a *app) examTasksCmd(o *examOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "tasks",
		Short: "List the tasks of the round with area, minutes, points and the time left",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lang, r, e, err := a.examRound(o)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(a.out, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, tr(lang, "#\tAREA\tMIN\tPOINTS\tTITLE", "#\tBEREICH\tMIN\tPUNKTE\tTITEL"))
			for i, id := range r.Tasks {
				t := e.Task(id)
				area := t.Area
				if ar := e.Area(t.Area); ar != nil {
					area = ar.Title.In(lang)
				}
				_, _ = fmt.Fprintf(tw, "%d\t%s\t%d\t%d\t%s\n", i+1, area, t.Minutes, t.Total(), t.Title.In(lang))
			}
			_ = tw.Flush()
			a.printf("\n%s\n", a.timeLine(lang, r))
			return nil
		},
	}
}

func (a *app) examTaskCmd(o *examOpts) *cobra.Command {
	var hint bool
	cmd := &cobra.Command{
		Use:   "task <n>",
		Short: "Show one task (number from `exam tasks` or its id); --hint reveals the next hint",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lang, r, e, err := a.examRound(o)
			if err != nil {
				return err
			}
			i, err := taskIndex(r, args[0])
			if err != nil {
				return err
			}
			t := e.Task(r.Tasks[i])
			hints := t.Hints.In(lang)
			shown := 0
			if i < len(r.Hints) {
				shown = r.Hints[i]
			}
			if hint {
				if shown >= len(hints) {
					a.printf("%s\n\n", tr(lang, "There are no more hints for this task.", "Mehr Hinweise gibt es zu dieser Aufgabe nicht."))
				} else {
					var nr exam.Round
					if err := a.examCall("POST", "/exam/hint", daemon.ExamHintRequest{Task: i}, &nr); err != nil {
						return err
					}
					shown = nr.Hints[i]
				}
			}
			home := r.Dir + "/"
			a.printf("%s %d/%d: %s\n", tr(lang, "Task", "Aufgabe"), i+1, len(r.Tasks), t.Title.In(lang))
			area := t.Area
			if ar := e.Area(t.Area); ar != nil {
				area = ar.Title.In(lang)
			}
			a.printf("%s · %d min · %d %s · namespace %s\n\n", area, t.Minutes, t.Total(), tr(lang, "points", "Punkte"), t.Namespace)
			for _, l := range t.Text.In(lang) {
				a.printf("%s\n", indent(wrap(strings.ReplaceAll(l, "~/", home), 76), "  "))
			}
			for h := 0; h < shown && h < len(hints); h++ {
				a.printf("\n%s %d/%d:\n%s\n", tr(lang, "Hint", "Hinweis"), h+1, len(hints), indent(wrap(strings.ReplaceAll(hints[h], "~/", home), 76), "  "))
			}
			a.printf("\n%s\n", a.timeLine(lang, r))
			return nil
		},
	}
	cmd.Flags().BoolVar(&hint, "hint", false, "reveal the next hint (the round then counts as practice with help)")
	return cmd
}

func (a *app) examStatusCmd(o *examOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the time left of the round",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lang, r, e, err := a.examRound(o)
			if err != nil {
				return err
			}
			a.printf("%s: %s, %d %s\n", tr(lang, "Exam", "Übung"), strings.ToUpper(e.ID), len(r.Tasks), tr(lang, "tasks", "Aufgaben"))
			a.printf("%s: %s\n", tr(lang, "Started", "Begonnen"), r.StartedAt.Local().Format("15:04"))
			a.printf("%s\n", a.timeLine(lang, r))
			return nil
		},
	}
}

func (a *app) examSubmitCmd(o *examOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "submit",
		Short: "Grade the round: every check point, task and area, total against the target",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lang, r, e, err := a.examRound(o)
			if err != nil {
				return err
			}
			if r.EndedAt == nil {
				if err := needsUpdate(e, lang); err != nil {
					return err
				}
				results, err := a.grade(e, r)
				if err != nil {
					return err
				}
				var done exam.Round
				if err := a.examCall("POST", "/exam/finish", daemon.ExamFinishRequest{Results: results}, &done); err != nil {
					return err
				}
				r = &done
			}
			a.printReport(lang, e, r)
			return nil
		},
	}
}

func (a *app) examStopCmd(o *examOpts) *cobra.Command {
	var keep bool
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "End the round and restore the cluster from before it (--keep keeps the exam cluster)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lang, err := o.language()
			if err != nil {
				return err
			}
			var r exam.Round
			if err := a.examCall("POST", "/exam/stop", daemon.ExamStopRequest{Restore: !keep}, &r); err != nil {
				return err
			}
			a.printf("%s\n", tr(lang, "The practice exam has ended.", "Die Übung ist beendet."))
			if keep {
				a.printf("%s\n", tr(lang, "The exam cluster was kept as it is.", "Der Prüfungscluster bleibt, wie er ist."))
			} else {
				a.printf("%s\n", tr(lang, "The cluster from before the exam was restored.", "Der Cluster von vor der Übung ist wiederhergestellt."))
			}
			a.printf("%s %s\n", tr(lang, "Your files stay in", "Deine Dateien bleiben in"), r.Dir)
			return nil
		},
	}
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the exam cluster instead of restoring the previous one")
	return cmd
}

// examCall is call with a hint for a simulator that is older than the CLI.
func (a *app) examCall(method, path string, body, out any) error {
	err := a.call(method, path, body, out)
	if err != nil && strings.Contains(err.Error(), "unknown admin endpoint") {
		return fmt.Errorf("the running simulator is older than this %s: restart it with `%s stop && %s start`", brand.Binary, brand.Binary, brand.Binary)
	}
	return err
}

// examRound loads the running round and its cached package.
func (a *app) examRound(o *examOpts) (string, *exam.Round, *exam.Exam, error) {
	lang, err := o.language()
	if err != nil {
		return "", nil, nil, err
	}
	var r exam.Round
	if err := a.examCall("GET", "/exam", nil, &r); err != nil {
		return "", nil, nil, err
	}
	src, err := a.examSource(o)
	if err != nil {
		return "", nil, nil, err
	}
	e, err := src.Cached(r.Exam)
	if err != nil {
		return "", nil, nil, fmt.Errorf("the tasks of the running exam are not in the cache (%w): end it with `%s exam stop`", err, brand.Binary)
	}
	if e.Version != r.Version {
		return "", nil, nil, fmt.Errorf("the cached tasks (version %s) do not belong to the running round (version %s): end it with `%s exam stop`", e.Version, r.Version, brand.Binary)
	}
	for _, id := range r.Tasks {
		if e.Task(id) == nil {
			return "", nil, nil, fmt.Errorf("task %q of the round is not in the package: end it with `%s exam stop`", id, brand.Binary)
		}
	}
	return lang, &r, e, nil
}

// needsUpdate refuses packages with tasks or check points this version
// cannot grade.
func needsUpdate(e *exam.Exam, lang string) error {
	missing := exam.Unsupported(e)
	if len(missing) == 0 {
		return nil
	}
	return errors.New(tr(lang,
		"this version of KubeDrill does not know all check points of the tasks ("+strings.Join(missing, ", ")+"). Update KubeDrill: brew upgrade kubedrill",
		"diese KubeDrill-Version kennt nicht alle Prüfpunkte der Aufgaben ("+strings.Join(missing, ", ")+"). KubeDrill aktualisieren: brew upgrade kubedrill"))
}

// grade runs the commands of the graders in the simulator and decides the
// check points locally.
func (a *app) grade(e *exam.Exam, r *exam.Round) ([]exam.TaskResult, error) {
	var commands [][]string
	var gs []exam.Grader
	reads := map[string]bool{}
	for _, id := range r.Tasks {
		g, _ := exam.GraderFor(e.ID, id)
		gs = append(gs, g)
		commands = append(commands, g.Commands...)
		for _, f := range g.Reads {
			reads[f] = true
		}
	}
	var probe daemon.ExamProbeResponse
	if len(commands) > 0 {
		if err := a.examCall("POST", "/exam/probe", daemon.ExamProbeRequest{Commands: commands, Settle: exam.Settle}, &probe); err != nil {
			return nil, err
		}
		if len(probe.Results) != len(commands) {
			return nil, fmt.Errorf("grading: %d results for %d commands", len(probe.Results), len(commands))
		}
	}
	files := exam.Files{}
	for name := range reads {
		files[name] = readExamFile(r.Dir, name)
	}
	results := make([]exam.TaskResult, len(r.Tasks))
	at := 0
	for i, id := range r.Tasks {
		n := len(gs[i].Commands)
		results[i] = exam.Score(e.Task(id), gs[i].Check(probe.Results[at:at+n], files))
		at += n
	}
	return results, nil
}

func (a *app) printReport(lang string, e *exam.Exam, r *exam.Round) {
	ended := r.EndsAt
	if r.EndedAt != nil {
		ended = *r.EndedAt
	}
	if !ended.Before(r.EndsAt) {
		a.printf("%s\n\n", tr(lang, "Time is up.", "Die Zeit ist um."))
	}
	for i, id := range r.Tasks {
		t := e.Task(id)
		var res exam.TaskResult
		if i < len(r.Results) {
			res = r.Results[i]
		}
		a.printf("%d. %s – %d/%d\n", i+1, t.Title.In(lang), res.Points, t.Total())
		for _, c := range t.Checks {
			mark := "[ ]"
			note := ""
			switch exam.Verdict(t, res, c.ID) {
			case "ok":
				mark = "[x]"
			case "later":
				mark = "[-]"
				note = " " + tr(lang, "(only counts together with another check)", "(zählt erst zusammen mit einem anderen Punkt)")
			}
			a.printf("   %s %s (%d)%s\n", mark, c.In(lang), c.Points, note)
		}
	}
	s := exam.Summarize(e, r.Tasks, r.Results)
	a.printf("\n%s\n", tr(lang, "Areas:", "Bereiche:"))
	tw := tabwriter.NewWriter(a.out, 0, 2, 2, ' ', 0)
	for _, ar := range s.Areas {
		_, _ = fmt.Fprintf(tw, "  %s\t%d/%d\n", ar.Title.In(lang), ar.Points, ar.Of)
	}
	_ = tw.Flush()
	a.printf("\n%s: %d/%d = %d %%  ", tr(lang, "Total", "Gesamt"), s.Points, s.Of, s.Percent)
	if s.Reached {
		a.printf("%s\n", tr(lang, fmt.Sprintf("target of %d %% reached.", e.Target), fmt.Sprintf("Zielwert %d %% erreicht.", e.Target)))
	} else {
		a.printf("%s\n", tr(lang, fmt.Sprintf("target of %d %% not reached yet.", e.Target), fmt.Sprintf("Zielwert %d %% noch nicht erreicht.", e.Target)))
	}
	a.printf("%s %s", tr(lang, "Ended after", "Beendet nach"), exam.Clock(ended.Sub(r.StartedAt)))
	hints := 0
	for _, h := range r.Hints {
		hints += h
	}
	if hints > 0 {
		en, de := fmt.Sprintf("with help (%d hints)", hints), fmt.Sprintf("mit Hilfe (%d Hinweise)", hints)
		if hints == 1 {
			en, de = "with help (1 hint)", "mit Hilfe (1 Hinweis)"
		}
		a.printf(", %s", tr(lang, en, de))
	}
	a.printf(".\n\n%s\n", tr(lang,
		"Practice, not proof: the result was computed on this computer and stays here; nothing is uploaded.",
		"Übung, kein Nachweis: Das Ergebnis entsteht auf diesem Rechner und bleibt dort, es wird nichts hochgeladen."))
	a.printf("%s\n", tr(lang, "`"+brand.Binary+" exam stop` restores your previous cluster.", "`"+brand.Binary+" exam stop` stellt deinen vorherigen Cluster wieder her."))
}

func (a *app) timeLine(lang string, r *exam.Round) string {
	if r.EndedAt != nil {
		return tr(lang, "The round is graded: `"+brand.Binary+" exam submit` shows the result again.", "Die Runde ist ausgewertet: `"+brand.Binary+" exam submit` zeigt das Ergebnis noch einmal.")
	}
	left := r.Left(time.Now())
	if left == 0 {
		return tr(lang, "Time is up. `"+brand.Binary+" exam submit` grades the round.", "Die Zeit ist um. `"+brand.Binary+" exam submit` wertet die Runde aus.")
	}
	return tr(lang, "Time left: "+exam.Clock(left), "Restzeit: "+exam.Clock(left))
}

func taskIndex(r *exam.Round, arg string) (int, error) {
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(r.Tasks) {
			return 0, fmt.Errorf("there are tasks 1 to %d", len(r.Tasks))
		}
		return n - 1, nil
	}
	for i, id := range r.Tasks {
		if id == arg {
			return i, nil
		}
	}
	return 0, fmt.Errorf("no task %q in this round (see `%s exam tasks`)", arg, brand.Binary)
}

func points(e *exam.Exam, tasks []string) int {
	n := 0
	for _, id := range tasks {
		n += e.Task(id).Total()
	}
	return n
}

// writeExamFiles empties the exam directory and writes the files of the
// package. The names were validated (relative, no "..", no hidden files).
func writeExamFiles(dir string, files map[string]string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the candidate works in this directory
		return err
	}
	for name, text := range files {
		if err := exam.ValidFileName(name); err != nil {
			return err
		}
		p := filepath.Join(dir, filepath.FromSlash(name))
		if rel, err := filepath.Rel(dir, p); err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("file %q is outside the exam directory", name)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // see above
			return err
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil { //nolint:gosec // see above
			return err
		}
	}
	return nil
}

// readExamFile reads a file the graders look at; missing or oversized files
// count as empty.
func readExamFile(dir, name string) string {
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, exam.MaxFileBytes+1))
	if err != nil || len(b) > exam.MaxFileBytes {
		return ""
	}
	return string(b)
}

func shellQuote(s string) string {
	if strings.ContainsAny(s, " '\"$`\\") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

// wrap breaks a line at spaces so that it fits the width.
func wrap(s string, width int) string {
	var out []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, w := range strings.Fields(para) {
			if line != "" && len([]rune(line))+1+len([]rune(w)) > width {
				out = append(out, line)
				line = w
				continue
			}
			if line != "" {
				line += " "
			}
			line += w
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
