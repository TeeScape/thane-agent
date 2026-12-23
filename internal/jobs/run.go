package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/config"
)

// ErrBusy means another run holds the report folder's lock.
var ErrBusy = errors.New("another `thane jobs run` is still running")

// ErrPartial is returned by an Asker whose answer is incomplete (the model
// hit its step limit); the text it returns is still kept.
var ErrPartial = errors.New("the model stopped at the step limit")

// Request is one question to a model, answered in thane's readonly mode.
type Request struct {
	Provider string
	Model    string
	Dir      string
	Prompt   string
	MaxSteps int
	// LocalOnly, set for private jobs, asks the answering process to
	// check again that Provider stays on this machine (or one of
	// PrivateHosts) and to refuse anything that would leave it.
	LocalOnly    bool
	PrivateHosts []string
}

// Asker answers a Request. thane's command runs itself with -p -mode
// readonly; tests use a fake.
type Asker func(ctx context.Context, req Request) (string, error)

// Statuses of a job run.
const (
	StatusOK        = "ok"
	StatusEscalated = "escalated" // triage: the stronger model looked too
	StatusFlagged   = "flagged"   // triage: needs a look, nothing to escalate to
	StatusPartial   = "partial"   // some parts failed or were cut short
	StatusCheck     = "check"     // answered, but some citations did not check out
	StatusSkipped   = "skipped"   // nothing to do
	StatusFailed    = "failed"
)

// Result is the outcome of one job.
type Result struct {
	Job      string
	Kind     string
	Status   string
	Report   string // path of the report written ("" for none)
	Detail   string // one line for the console
	Duration time.Duration
}

// Runner runs jobs.
type Runner struct {
	File      *File
	Providers map[string]config.ProviderEntry
	Ask       Asker
	Log       io.Writer // progress lines
	DryRun    bool
	Now       func() time.Time
	HTTP      *http.Client // for notifications (nil = default)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logf(format string, a ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, format+"\n", a...)
	}
}

// Run runs the jobs in order. It holds the report folder's lock for the
// whole run, removes old day folders and rebuilds the day's index.
func (r *Runner) Run(ctx context.Context, jobs []Job) ([]Result, error) {
	if !r.DryRun {
		unlock, err := lockDir(r.File.ReportDir)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if removed, err := prune(r.File.ReportDir, r.File.KeepDays, r.now()); err != nil {
			r.logf("warning: removing old reports: %v", err)
		} else if len(removed) > 0 {
			r.logf("removed %d old report folder(s)", len(removed))
		}
	}
	var results []Result
	days := map[string]bool{}
	for i := range jobs {
		if ctx.Err() != nil {
			break
		}
		res := r.runJob(ctx, &jobs[i])
		results = append(results, res)
		if res.Report != "" {
			days[filepath.Dir(res.Report)] = true
		}
	}
	for d := range days {
		if err := writeIndex(d); err != nil {
			r.logf("warning: index: %v", err)
		}
	}
	if n := r.File.Notify; n != nil && !r.DryRun && len(results) > 0 {
		// Its own deadline: a cancelled run still says what happened.
		sent, err := n.send(context.WithoutCancel(ctx), r.HTTP, results)
		switch {
		case err != nil:
			r.logf("warning: %v", err)
		case sent:
			r.logf("notification sent")
		}
	}
	return results, ctx.Err()
}

// part is one ask: a label for the report and the material.
type part struct {
	label    string
	material string
	file     string // per-file mode: the file it came from
}

// runJob runs one job and writes its report.
func (r *Runner) runJob(ctx context.Context, j *Job) Result {
	start := r.now()
	res := Result{Job: j.Name, Kind: j.Kind}
	r.logf("%s (%s): starting", j.Name, j.Kind)
	finish := func(status, detail string) Result {
		res.Status, res.Detail, res.Duration = status, detail, r.now().Sub(start)
		r.logf("%s: %s%s", j.Name, status, prefixed(" - ", detail))
		return res
	}

	entry, ok := r.Providers[j.Provider]
	if !ok {
		return finish(StatusFailed, fmt.Sprintf("unknown provider %q", j.Provider))
	}
	if j.Kind == KindPrivate {
		if err := CheckLocal(j.Provider, entry, r.File.PrivateHosts); err != nil {
			return finish(StatusFailed, "refused: "+err.Error())
		}
	}
	if j.EscalateProvider != "" {
		if _, ok := r.Providers[j.EscalateProvider]; !ok {
			return finish(StatusFailed, fmt.Sprintf("unknown escalate_provider %q", j.EscalateProvider))
		}
	}
	if st, err := os.Stat(j.Dir); err != nil || !st.IsDir() {
		return finish(StatusFailed, fmt.Sprintf("dir %s is not a folder", j.Dir))
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(j.timeoutMin())*time.Minute)
	defer cancel()

	var st *state
	if j.perFile() {
		st = loadState(r.File.ReportDir, j.Name)
	}
	parts, inputDesc, notes, mtimes, err := r.gather(ctx, j, st)
	if err != nil {
		return finish(StatusFailed, err.Error())
	}
	if len(parts) == 0 {
		if st != nil && !r.DryRun {
			// Keep the unreadable files marked, so later runs move on.
			if err := st.save(r.File.ReportDir, j.Name); err != nil {
				r.logf("warning: %s: saving state: %v", j.Name, err)
			}
		}
		return finish(StatusSkipped, inputDesc)
	}

	where := locality(j.Provider, entry, r.File.PrivateHosts)
	if r.DryRun {
		total := 0
		for _, p := range parts {
			total += len(p.material)
		}
		detail := fmt.Sprintf("would ask %s (%s) %d time(s), %s in all; input: %s",
			providerLabel(j.Provider, j.Model), where, len(parts), size(total), inputDesc)
		for _, p := range parts {
			r.logf("  - %s (%s)", p.label, size(len(p.material)))
		}
		return finish("dry-run", detail)
	}

	// Ask, part by part.
	var body strings.Builder
	failed, cut := 0, 0
	doneFiles := map[string]bool{}
	failedFiles := map[string]bool{}
	var answers []string
	var cites citeResult
	var skipped []string // lines no item cites
	var missed []string  // files with numbers that nothing was cited from
	sections := 0        // files (or parts of files) that got an answer
	listsItems := j.cite() && j.Kind != KindReview && j.Kind != KindTriage
parts:
	for i, p := range parts {
		if len(parts) > 1 {
			r.logf("%s: part %d/%d: %s", j.Name, i+1, len(parts), p.label)
			fmt.Fprintf(&body, "## %s\n\n", p.label)
		}
		ans, err := r.Ask(ctx, Request{
			Provider: j.Provider, Model: j.Model, Dir: j.Dir,
			Prompt: buildPrompt(j, p.label, p.material), MaxSteps: j.maxSteps(),
			LocalOnly: j.Kind == KindPrivate, PrivateHosts: r.File.PrivateHosts,
		})
		ans = strings.TrimSpace(ans)
		switch {
		case err == nil:
		case errors.Is(err, ErrPartial):
			cut++
		default:
			failed++
			if p.file != "" {
				failedFiles[p.file] = true
			}
			fmt.Fprintf(&body, "_No answer: %s_\n\n", oneLine(err.Error(), 400))
			if ctx.Err() != nil {
				fmt.Fprintf(&body, "_Stopped: the job's time limit (%d min) ran out or the run was cancelled._\n\n", j.timeoutMin())
				break parts
			}
			continue
		}
		if ans == "" {
			ans = "_(empty answer)_"
		}
		raw := ans // the verdict is read from the model's own words
		if j.cite() {
			var c citeResult
			ans, c = checkCitations(ans, p.material)
			cites.add(c)
		}
		if listsItems {
			skipped = append(skipped, leftOut(raw, p.material)...)
			s := fileSections(p.label, p.material)
			sections += len(s)
			missed = append(missed, untouched(raw, s)...)
		}
		if errors.Is(err, ErrPartial) {
			ans += "\n\n_(cut short: the model reached its step limit)_"
		}
		body.WriteString(ans)
		body.WriteString("\n\n")
		answers = append(answers, raw)
		if p.file != "" {
			doneFiles[p.file] = true
		}
	}
	status := StatusOK
	detail := fmt.Sprintf("%d part(s)", len(parts))
	if failed == len(parts) {
		status = StatusFailed
		detail = "no part got an answer"
	} else if failed > 0 || cut > 0 {
		status = StatusPartial
		detail = fmt.Sprintf("%d of %d part(s) without an answer, %d cut short", failed, len(parts), cut)
	}

	var extra strings.Builder
	if j.cite() && status != StatusFailed {
		fmt.Fprintf(&extra, "- sources: %s\n", cites)
		if cites.problems() > 0 {
			if status == StatusOK {
				status = StatusCheck
			}
			detail += fmt.Sprintf("; %d item(s) to check (see the report)", cites.problems())
		} else if cites.ItemsChecked == 0 && listsItems {
			// There was input, yet the answer is NONE. Small models say
			// that wrongly at times, so a person should look. A review
			// may well find nothing, and triage has its own verdict.
			if status == StatusOK {
				status = StatusCheck
			}
			detail += "; the model reported nothing"
		}
	}
	// Going past one file among several is like answering NONE for it.
	// With a single file the rules above are enough: its only number may
	// be a date at the top that no item has a reason to cite.
	if len(missed) > 0 && sections > 1 && cites.ItemsChecked > 0 {
		if status == StatusOK {
			status = StatusCheck
		}
		detail += fmt.Sprintf("; nothing cited from %d of %d file(s) or part(s)", len(missed), sections)
		fmt.Fprintf(&extra, "- nothing cited from: %s\n", oneLine(strings.Join(missed, ", "), 300))
	}
	if len(skipped) > 0 {
		fmt.Fprintf(&extra, "- not cited: %d line(s) with numbers, listed at the end\n", len(skipped))
		body.WriteString(leftOutSection(skipped))
	}

	// Triage: read the verdict and escalate when asked to.
	if j.Kind == KindTriage && status != StatusFailed {
		verdict := VerdictOK
		for _, a := range answers {
			switch parseVerdict(a) {
			case VerdictEscalate:
				verdict = VerdictEscalate
			case VerdictUnclear:
				if verdict == VerdictOK {
					verdict = VerdictUnclear
				}
			}
		}
		fmt.Fprintf(&extra, "- verdict: %s\n", verdict)
		if verdict != VerdictOK {
			status = StatusFlagged
			detail = "verdict " + verdict
			if verdict == VerdictUnclear {
				detail += " (no VERDICT line, or OK without reasons: treated as needing a look)"
			}
			if j.EscalateProvider != "" {
				r.logf("%s: escalating to %s", j.Name, j.EscalateProvider)
				all := joinParts(parts)
				full, _ := fit(all, 4*j.maxInput()) // the stronger model takes more
				ans, err := r.Ask(ctx, Request{
					Provider: j.EscalateProvider, Model: j.EscalateModel, Dir: j.Dir,
					Prompt:   buildEscalatePrompt(j, "material", full, strings.Join(answers, "\n\n")),
					MaxSteps: j.maxSteps(),
				})
				body.WriteString("## Second look: " + providerLabel(j.EscalateProvider, j.EscalateModel) + "\n\n")
				if err != nil && !errors.Is(err, ErrPartial) {
					fmt.Fprintf(&body, "_No answer: %s_\n\n", oneLine(err.Error(), 400))
					detail += "; escalation failed"
				} else {
					body.WriteString(strings.TrimSpace(ans) + "\n\n")
					status = StatusEscalated
					detail += "; escalated to " + j.EscalateProvider
				}
			}
		}
	}

	end := r.now()
	var rep strings.Builder
	fmt.Fprintf(&rep, "# %s (%s)\n\n", j.Name, j.Kind)
	fmt.Fprintf(&rep, "- status: %s\n", status)
	fmt.Fprintf(&rep, "- started: %s\n", start.Format("2006-01-02 15:04"))
	fmt.Fprintf(&rep, "- finished: %s\n", end.Format("15:04"))
	fmt.Fprintf(&rep, "- took: %s\n", end.Sub(start).Round(time.Second))
	fmt.Fprintf(&rep, "- model: %s (%s)\n", providerLabel(j.Provider, j.Model), where)
	fmt.Fprintf(&rep, "- input: %s\n", inputDesc)
	rep.WriteString(extra.String())
	for _, n := range notes {
		fmt.Fprintf(&rep, "- note: %s\n", n)
	}
	rep.WriteString("\nWritten by a model in read-only mode: check before acting on it.\n\n---\n\n")
	rep.WriteString(body.String())

	dayDir := filepath.Join(r.File.ReportDir, start.Format(dayLayout))
	path := filepath.Join(dayDir, j.Name+".md")
	if st != nil {
		// Each per-file run covers other files: keep earlier reports of
		// the day instead of replacing them.
		var err error
		if path, err = freeReportPath(dayDir, j.Name); err != nil {
			return finish(StatusFailed, "writing the report: "+err.Error())
		}
	}
	if err := writeDayFile(dayDir, path, []byte(rep.String())); err != nil {
		return finish(StatusFailed, "writing the report: "+err.Error())
	}
	res.Report = path

	// Only now, with the report saved, remember which files were covered.
	if st != nil {
		for f := range doneFiles {
			if !failedFiles[f] {
				st.mark(f, mtimes[f], r.now())
			}
		}
		if err := st.save(r.File.ReportDir, j.Name); err != nil {
			r.logf("warning: %s: saving state: %v", j.Name, err)
		}
	}
	return finish(status, detail)
}

// gather collects the job's input as parts to ask about. It returns a
// description of the input for the report, and notes (files skipped).
// mtimes holds, in per-file mode, each chosen file's modification time.
func (r *Runner) gather(ctx context.Context, j *Job, st *state) ([]part, string, []string, map[string]time.Time, error) {
	max := j.maxInput()
	if j.Command != "" {
		out, err := runCommand(ctx, j.Dir, j.Command)
		if err != nil {
			return nil, "", nil, nil, err
		}
		if strings.TrimSpace(out) == "" {
			return nil, "the command printed nothing", nil, nil, nil
		}
		desc := fmt.Sprintf("command `%s` (%s", oneLine(j.Command, 120), size(len(out)))
		material, cut := fit(out, max)
		if cut {
			desc += fmt.Sprintf(", cut to %s", size(max))
		}
		return []part{{label: "command output", material: material}}, desc + ")", nil, nil, nil
	}

	files, err := matchFiles(j.Dir, j.Files)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if len(files) == 0 {
		return nil, "no files match " + strings.Join(j.Files, ", "), nil, nil, nil
	}

	var notes []string
	if !j.perFile() {
		var b strings.Builder
		used := 0
		for _, f := range files {
			text, err := readText(j.Dir, f)
			if err != nil {
				notes = append(notes, "skipped "+f+": "+oneLine(err.Error(), 120))
				continue
			}
			fmt.Fprintf(&b, "=== file: %s ===\n%s\n", f, text)
			used++
		}
		if used == 0 {
			return nil, "no readable files", notes, nil, nil
		}
		all := b.String()
		if used == 1 {
			// One file needs no heading, and a small model may copy the
			// name from it as its source.
			_, all, _ = strings.Cut(all, "\n")
		}
		material, cut := fit(all, max)
		desc := fmt.Sprintf("%d file(s), %s", used, size(len(all)))
		if cut {
			desc += fmt.Sprintf(", cut to %s", size(max))
		}
		return []part{{label: "files", material: material}}, desc, notes, nil, nil
	}

	// Per file: pick the files due for a look.
	var cands []candidate
	mtimes := map[string]time.Time{}
	for _, f := range files {
		info, err := os.Stat(filepath.Join(j.Dir, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		cands = append(cands, candidate{path: f, mtime: info.ModTime()})
		mtimes[f] = info.ModTime()
	}
	revisit := time.Duration(j.RevisitDays) * 24 * time.Hour
	due := st.pick(cands, len(cands), r.now(), revisit)
	if len(due) == 0 {
		return nil, fmt.Sprintf("all %d matching file(s) already looked at and unchanged", len(files)), nil, nil, nil
	}
	// Take due files in order until max_files of them could be read, so
	// unreadable files (binary, too large) do not use up the batch.
	var parts []part
	var chosen []string
	for _, f := range due {
		if len(chosen) >= j.maxFiles() {
			break
		}
		text, err := readText(j.Dir, f)
		if err != nil {
			notes = append(notes, "skipped "+f+": "+oneLine(err.Error(), 120))
			if errors.Is(err, errBinary) {
				st.mark(f, mtimes[f], r.now()) // not again until it changes; other errors retry
			}
			continue
		}
		chosen = append(chosen, f)
		chunks := split(text, max)
		for i, c := range chunks {
			label := f
			if len(chunks) > 1 {
				label = fmt.Sprintf("%s (part %d/%d)", f, i+1, len(chunks))
			}
			parts = append(parts, part{label: label, material: c, file: f})
		}
	}
	if len(chosen) == 0 {
		return nil, "no readable files among those due", notes, nil, nil
	}
	desc := fmt.Sprintf("%d of %d matching file(s) this run", len(chosen), len(files))
	if len(due) > len(chosen)+len(notes) {
		desc += "; the rest wait for later runs"
	}
	return parts, desc, notes, mtimes, nil
}

func joinParts(parts []part) string {
	if len(parts) == 1 {
		return parts[0].material
	}
	var b strings.Builder
	for _, p := range parts {
		fmt.Fprintf(&b, "=== %s ===\n%s\n", p.label, p.material)
	}
	return b.String()
}

func providerLabel(provider, model string) string {
	if model == "" {
		return provider
	}
	return provider + " / " + model
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}
