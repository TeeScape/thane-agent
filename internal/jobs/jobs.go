// Package jobs runs unattended, read-only tasks for a small local model:
// summarising logs, triaging changes before a bigger model sees them,
// noting problems in code, drafting documentation, and working on private
// files that must not leave the machine.
//
// A job never lets the model change anything. The runner gathers the input
// itself (a shell command the user configured, or files), hands it to the
// model in thane's readonly mode, and writes the answer to a report file
// outside the project. The user reads the reports and decides what to do.
package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Kinds of job.
const (
	KindSummarize = "summarize" // condense logs, git history, notes
	KindTriage    = "triage"    // decide whether something needs a bigger model
	KindReview    = "review"    // note problems in code, never fix them
	KindDraft     = "draft"     // draft documentation for a person to edit
	KindPrivate   = "private"   // any task on data that must stay on this machine
)

// Kinds lists every kind.
var Kinds = []string{KindSummarize, KindTriage, KindReview, KindDraft, KindPrivate}

// Defaults.
const (
	DefaultKeepDays   = 30
	DefaultMaxInputKB = 24 // small local models have small context windows
	DefaultMaxFiles   = 10
	DefaultTimeoutMin = 60
	DefaultMaxSteps   = 6
	maxJobsFile       = 1 << 20
)

// File is the jobs file (by default jobs.json next to config.json).
type File struct {
	// ReportDir holds one folder per day of reports. "~/" is expanded.
	ReportDir string `json:"report_dir"`
	// KeepDays removes day folders older than this (0 = DefaultKeepDays,
	// negative = keep everything).
	KeepDays int `json:"keep_days"`
	// Provider and Model are the defaults for jobs that set none.
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	// Language asks for reports in this language (e.g. "Thai").
	Language string `json:"language,omitempty"`
	// PrivateHosts are extra hosts (besides loopback) the user trusts as
	// "this machine" for private jobs, e.g. another box on the home LAN.
	PrivateHosts []string `json:"private_hosts,omitempty"`
	// Notify, when set, sends a short message after a run that has
	// something to look at.
	Notify *Notify `json:"notify,omitempty"`
	Jobs   []Job   `json:"jobs"`
}

// Job is one task.
type Job struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Dir is the working directory: where Command runs, Files are
	// matched, and the model's read tools look. "~/" is expanded.
	Dir string `json:"dir,omitempty"`
	// Command is run with sh -c in Dir; its standard output is the input.
	Command string `json:"command,omitempty"`
	// Files are glob patterns relative to Dir; "**" matches any number of
	// folders. Hidden folders, .git, node_modules and vendor are skipped.
	Files []string `json:"files,omitempty"`
	// Prompt is added to the built-in instructions for the kind.
	Prompt string `json:"prompt,omitempty"`

	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Language string `json:"language,omitempty"`

	// EscalateProvider (triage only) gets the input again, with the small
	// model's notes, when the small model says it needs a closer look.
	EscalateProvider string `json:"escalate_provider,omitempty"`
	EscalateModel    string `json:"escalate_model,omitempty"`

	// PerFile asks the model about one file at a time (default: true for
	// review and draft, false otherwise).
	PerFile *bool `json:"per_file,omitempty"`
	// MaxFiles bounds the files one run looks at in per-file mode; the
	// next run continues with files not looked at yet, so a whole project
	// gets covered over several runs.
	MaxFiles int `json:"max_files,omitempty"`
	// RevisitDays looks again at an unchanged file this many days after
	// its last look (0 = only new or changed files).
	RevisitDays int `json:"revisit_days,omitempty"`
	// Cite asks the model to back every item with a piece of the material
	// copied word for word, which thane then checks (default: true for
	// private jobs).
	Cite       *bool `json:"cite,omitempty"`
	MaxInputKB int   `json:"max_input_kb,omitempty"`
	TimeoutMin int   `json:"timeout_min,omitempty"`
	MaxSteps   int   `json:"max_steps,omitempty"`
	Disabled   bool  `json:"disabled,omitempty"`
}

// perFile reports whether the job asks about one file at a time.
func (j *Job) perFile() bool {
	if j.PerFile != nil {
		return *j.PerFile
	}
	return j.Kind == KindReview || j.Kind == KindDraft
}

// cite reports whether the job's answers must cite the material.
func (j *Job) cite() bool {
	if j.Cite != nil {
		return *j.Cite
	}
	return j.Kind == KindPrivate
}

func (j *Job) maxFiles() int {
	if j.MaxFiles > 0 {
		return j.MaxFiles
	}
	return DefaultMaxFiles
}

func (j *Job) maxInput() int {
	if j.MaxInputKB > 0 {
		return j.MaxInputKB << 10
	}
	return DefaultMaxInputKB << 10
}

func (j *Job) maxSteps() int {
	if j.MaxSteps > 0 {
		return j.MaxSteps
	}
	return DefaultMaxSteps
}

func (j *Job) timeoutMin() int {
	if j.TimeoutMin > 0 {
		return j.TimeoutMin
	}
	return DefaultTimeoutMin
}

// DefaultPath is $THANE_JOBS, else jobs.json in the folder of configPath.
func DefaultPath(configPath string) string {
	if p := os.Getenv("THANE_JOBS"); p != "" {
		return p
	}
	if configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), "jobs.json")
}

// Load reads, fills in and checks a jobs file.
func Load(path string) (*File, error) {
	if path == "" {
		return nil, errors.New("no jobs file: set $THANE_JOBS or use -jobs")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s does not exist; create one with: thane jobs init", path)
		}
		return nil, err
	}
	if len(data) > maxJobsFile {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	return Parse(data, path)
}

// Parse decodes a jobs file; where names it in errors.
func Parse(data []byte, where string) (*File, error) {
	var f File
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %v", where, err)
	}
	if err := f.normalize(); err != nil {
		return nil, fmt.Errorf("%s: %v", where, err)
	}
	return &f, nil
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// reservedNameRE: index.md is the day's index, and <job>-2.md ... hold a
// per-file job's later reports of the same day.
var reservedNameRE = regexp.MustCompile(`(?i)^index$|-\d+$`)

func (f *File) normalize() error {
	if strings.TrimSpace(f.ReportDir) == "" {
		return errors.New(`"report_dir" is required`)
	}
	rd, err := expandHome(f.ReportDir)
	if err != nil {
		return err
	}
	f.ReportDir = rd
	if f.KeepDays == 0 {
		f.KeepDays = DefaultKeepDays
	}
	if f.Notify != nil {
		if err := f.Notify.normalize(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i := range f.Jobs {
		j := &f.Jobs[i]
		if reservedNameRE.MatchString(j.Name) {
			return fmt.Errorf("job %q: the name is reserved (index, and names ending in -<number>, are used for report files)", j.Name)
		}
		if !nameRE.MatchString(j.Name) {
			return fmt.Errorf("job %d: name %q must be letters, digits, '.', '_' or '-' (at most 64)", i+1, j.Name)
		}
		if seen[j.Name] {
			return fmt.Errorf("job %q is defined twice", j.Name)
		}
		seen[j.Name] = true
		if !validKind(j.Kind) {
			return fmt.Errorf("job %q: kind %q is not one of %s", j.Name, j.Kind, strings.Join(Kinds, ", "))
		}
		if j.Command == "" && len(j.Files) == 0 {
			return fmt.Errorf("job %q: needs \"command\" or \"files\" for its input", j.Name)
		}
		if j.Command != "" && len(j.Files) > 0 {
			return fmt.Errorf("job %q: use either \"command\" or \"files\", not both", j.Name)
		}
		if j.perFile() && len(j.Files) == 0 {
			return fmt.Errorf("job %q: \"per_file\" needs \"files\"", j.Name)
		}
		if j.Kind == KindPrivate && strings.TrimSpace(j.Prompt) == "" {
			return fmt.Errorf("job %q: private jobs need a \"prompt\" saying what to do", j.Name)
		}
		if j.RevisitDays < 0 {
			return fmt.Errorf("job %q: \"revisit_days\" cannot be negative", j.Name)
		}
		if j.EscalateProvider != "" && j.Kind != KindTriage {
			return fmt.Errorf("job %q: only triage jobs can escalate", j.Name)
		}
		if j.Dir == "" {
			j.Dir = "~"
		}
		if j.Dir, err = expandHome(j.Dir); err != nil {
			return fmt.Errorf("job %q: %v", j.Name, err)
		}
		if !filepath.IsAbs(j.Dir) {
			return fmt.Errorf("job %q: \"dir\" must be an absolute path or start with ~/", j.Name)
		}
		if j.Provider == "" {
			j.Provider = f.Provider
		}
		if j.Model == "" && j.Provider == f.Provider {
			j.Model = f.Model
		}
		if j.Language == "" {
			j.Language = f.Language
		}
		if j.Provider == "" {
			return fmt.Errorf("job %q: no provider (set \"provider\" on the job or the file)", j.Name)
		}
		for _, p := range j.Files {
			if filepath.IsAbs(p) || strings.HasPrefix(p, "..") {
				return fmt.Errorf("job %q: file pattern %q must be relative to \"dir\"", j.Name, p)
			}
		}
	}
	return nil
}

func validKind(k string) bool {
	for _, x := range Kinds {
		if k == x {
			return true
		}
	}
	return false
}

// Find returns the named jobs, or every enabled job when names is empty.
func (f *File) Find(names []string) ([]Job, error) {
	if len(names) == 0 {
		var out []Job
		for _, j := range f.Jobs {
			if !j.Disabled {
				out = append(out, j)
			}
		}
		return out, nil
	}
	var out []Job
	for _, n := range names {
		found := false
		for _, j := range f.Jobs {
			if j.Name == n {
				out = append(out, j)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("no job named %q", n)
		}
	}
	return out, nil
}

// expandHome turns a leading "~" or "~/" into the home directory.
func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return filepath.Clean(p), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("cannot expand %q: no home directory", p)
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}
