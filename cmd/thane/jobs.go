package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/jobs"
)

const jobsUsage = `thane jobs - unattended read-only jobs for a local model

Usage:
  thane jobs init [-jobs FILE]                 write an example jobs file (every job disabled)
  thane jobs list [-jobs FILE]                 show the jobs
  thane jobs run [-dry-run] [-jobs FILE] [name ...]
                                               run the named jobs, or every enabled one
  thane jobs notify-test [-jobs FILE]          send a test message through "notify"

Each job gathers its input (a shell command's output, or files), asks the
model in readonly mode (it cannot change files or run commands), and writes
a report to report_dir/YYYY-MM-DD/<name>.md. Kinds: summarize, triage,
review, draft, private. Private jobs refuse any provider that is not on this
machine. -dry-run runs the input commands and reads the files to show what
each job would send, but asks no model and writes no report.

With "notify" set, a run that has something to look at (failed, flagged,
escalated, check, partial) sends one short message: job names, statuses and
report names only, never the model's answers.

The jobs file is $THANE_JOBS, or jobs.json next to the config file.
`

// cmdJobs is `thane jobs ...`.
func cmdJobs(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, jobsUsage)
		if len(args) == 0 {
			return exitError
		}
		return exitOK
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("thane jobs "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, jobsUsage) }
	jobsPath := fs.String("jobs", "", "jobs file (default: $THANE_JOBS or jobs.json next to the config file)")
	cfgPath := fs.String("config", "", "config file (default: $THANE_CONFIG or ~/.config/thane/config.json)")
	dry := false
	if sub == "run" {
		fs.BoolVar(&dry, "dry-run", false, "gather input and show what each job would send; ask no model, write no report")
	}
	if err := fs.Parse(rest); err != nil {
		return exitCodeForFlagError(err)
	}
	if *cfgPath == "" {
		*cfgPath = config.DefaultPath()
	}
	// Absolute, so each job's thane (started in the job's directory)
	// loads the same config this process checks.
	if *cfgPath != "" {
		if abs, err := filepath.Abs(*cfgPath); err == nil {
			*cfgPath = abs
		}
	}
	if *jobsPath == "" {
		*jobsPath = jobs.DefaultPath(*cfgPath)
	}

	switch sub {
	case "init":
		if fs.NArg() > 0 {
			errorf(stderr, "jobs init takes no arguments")
			return exitError
		}
		if err := jobs.WriteTemplate(*jobsPath); err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		fmt.Fprintf(stdout, "wrote %s\n", *jobsPath)
		fmt.Fprintln(stdout, `every job in it is disabled: edit "dir", "command" or "files", remove "disabled", then try: thane jobs run -dry-run`)
		return exitOK
	case "list":
		if fs.NArg() > 0 {
			errorf(stderr, "jobs list takes no arguments")
			return exitError
		}
		f, err := jobs.Load(*jobsPath)
		if err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		listJobs(stdout, f)
		return exitOK
	case "notify-test":
		if fs.NArg() > 0 {
			errorf(stderr, "jobs notify-test takes no arguments")
			return exitError
		}
		f, err := jobs.Load(*jobsPath)
		if err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		if err := jobs.SendTestNotification(context.Background(), f, nil); err != nil {
			errorf(stderr, "%v", err)
			return exitError
		}
		fmt.Fprintln(stdout, "test message sent")
		return exitOK
	case "run":
		return runJobs(*cfgPath, *jobsPath, fs.Args(), dry, stdout, stderr)
	default:
		errorf(stderr, "unknown jobs command %q (want init, list, run or notify-test)", sub)
		return exitError
	}
}

func listJobs(w io.Writer, f *jobs.File) {
	fmt.Fprintf(w, "reports: %s (kept %s)\n\n", f.ReportDir, keepText(f.KeepDays))
	if len(f.Jobs) == 0 {
		fmt.Fprintln(w, "no jobs")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tMODEL\tINPUT\tSTATE")
	for _, j := range f.Jobs {
		model := j.Provider
		if j.Model != "" {
			model += "/" + j.Model
		}
		input := "files " + strings.Join(j.Files, " ")
		if j.Command != "" {
			input = "command"
		}
		state := "enabled"
		if j.Disabled {
			state = "disabled"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", j.Name, j.Kind, model, sanitize(input), state)
	}
	tw.Flush()
}

func keepText(days int) string {
	if days < 0 {
		return "forever"
	}
	return strconv.Itoa(days) + " days"
}

func runJobs(cfgPath, jobsPath string, names []string, dry bool, stdout, stderr io.Writer) int {
	f, err := jobs.Load(jobsPath)
	if err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	cfg, warnings, err := config.Load(cfgPath)
	for _, w := range warnings {
		warnf(stderr, "%s", w)
	}
	if err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	list, err := f.Find(names)
	if err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no enabled jobs (remove \"disabled\" from a job in "+jobsPath+")")
		return exitOK
	}
	self, err := os.Executable()
	if err != nil {
		errorf(stderr, "cannot find the thane executable: %v", err)
		return exitError
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	r := &jobs.Runner{
		File:      f,
		Providers: cfg.Providers,
		Ask:       selfAsker(self, cfgPath),
		Log:       &timestamped{w: stdout},
		DryRun:    dry,
	}
	results, err := r.Run(ctx, list)
	if errors.Is(err, jobs.ErrBusy) {
		errorf(stderr, "%v", err)
		return exitError
	}
	if err != nil && ctx.Err() == nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	failed := 0
	for _, res := range results {
		if res.Status == jobs.StatusFailed {
			failed++
		}
	}
	if !dry {
		fmt.Fprintf(stdout, "%d job(s) run, %d failed; reports in %s\n", len(results), failed, f.ReportDir)
	}
	if ctx.Err() != nil {
		return exitInterrupt
	}
	if failed > 0 {
		return exitError
	}
	return exitOK
}

// Limits on a child thane's output.
const (
	maxAnswer     = 4 << 20
	maxChildErr   = 16 << 10
	childGraceful = 5 * time.Second
)

// selfAsker answers each request by running this thane binary in print
// mode, readonly, without saving a session. A separate process per ask
// keeps a job's model calls apart from each other and from the runner.
func selfAsker(self, cfgPath string) jobs.Asker {
	return func(ctx context.Context, req jobs.Request) (string, error) {
		args := []string{"-p", "-mode", "readonly", "-no-session", "-no-color",
			"-provider", req.Provider, "-max-steps", strconv.Itoa(req.MaxSteps)}
		if cfgPath != "" {
			args = append([]string{"-config", cfgPath}, args...)
		}
		if req.Model != "" {
			args = append(args, "-model", req.Model)
		}
		cmd := exec.CommandContext(ctx, self, args...)
		cmd.Dir = req.Dir
		cmd.Stdin = strings.NewReader(req.Prompt)
		cmd.Env = append(os.Environ(), "NO_COLOR=1")
		if req.LocalOnly {
			cmd.Env = append(cmd.Env, envLocalOnly+"="+localOnlyValue(req.PrivateHosts))
		}
		var out, errb tailBuffer
		out.max, errb.max = maxAnswer, maxChildErr
		out.head = true
		cmd.Stdout, cmd.Stderr = &out, &errb
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = childGraceful
		err := cmd.Run()
		answer := out.String()
		if err == nil {
			return answer, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == exitStepLimit {
			return answer, jobs.ErrPartial
		}
		if ctx.Err() != nil {
			return answer, ctx.Err()
		}
		return answer, fmt.Errorf("%v: %s", err, lastThaneError(errb.String()))
	}
}

// envLocalOnly, when set, makes thane refuse a provider that would send
// the conversation off this machine. Its value lists the extra hosts the
// user trusts (private_hosts), comma-separated; "1" means none.
const envLocalOnly = "THANE_LOCAL_ONLY"

func localOnlyValue(hosts []string) string {
	if len(hosts) == 0 {
		return "1"
	}
	return strings.Join(hosts, ",")
}

// localOnlyHosts reads envLocalOnly: on reports whether it is set.
func localOnlyHosts() (hosts []string, on bool) {
	v, ok := os.LookupEnv(envLocalOnly)
	if !ok || v == "" {
		return nil, false
	}
	if v == "1" {
		return nil, true
	}
	for _, h := range strings.Split(v, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts, true
}

// lastThaneError picks the most useful line of a child's stderr.
func lastThaneError(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "thane: ") && !strings.HasPrefix(l, "thane: warning:") {
			return oneLine(strings.TrimPrefix(l, "thane: "))
		}
	}
	if len(lines) > 0 {
		return oneLine(lines[len(lines)-1])
	}
	return "no error message"
}

// tailBuffer keeps at most max bytes: the first ones when head is set
// (answers), else the last ones (error output, where the end matters).
type tailBuffer struct {
	buf  bytes.Buffer
	max  int
	head bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.head {
		if room := b.max - b.buf.Len(); room > 0 {
			if len(p) > room {
				p = p[:room]
			}
			b.buf.Write(p)
		}
		return n, nil
	}
	b.buf.Write(p)
	if over := b.buf.Len() - b.max; over > 0 {
		b.buf.Next(over)
	}
	return n, nil
}

func (b *tailBuffer) String() string { return b.buf.String() }

// timestamped prefixes each line with the time, for logs under a timer.
type timestamped struct {
	w io.Writer
}

func (t *timestamped) Write(p []byte) (int, error) {
	stamp := time.Now().Format("15:04:05 ")
	var b strings.Builder
	for _, line := range strings.SplitAfter(string(p), "\n") {
		if line == "" {
			continue
		}
		b.WriteString(stamp)
		b.WriteString(sanitize(line))
	}
	if _, err := io.WriteString(t.w, b.String()); err != nil {
		return 0, err
	}
	return len(p), nil
}
