package jobs

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const dayLayout = "2006-01-02"

// writeFileAtomic writes data to p through a temporary file.
func writeFileAtomic(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// dayMarker, inside a day folder, shows thane created it; prune removes
// only folders that have it.
const dayMarker = ".thane-jobs"

const markerText = "created by thane jobs; this folder is removed after keep_days\n"

// ownedDay reports whether dir holds thane's marker: a regular file (not
// a link) with exactly markerText.
func ownedDay(dir string) bool {
	m := filepath.Join(dir, dayMarker)
	info, err := os.Lstat(m)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(markerText)) {
		return false
	}
	b, err := os.ReadFile(m)
	return err == nil && string(b) == markerText
}

// writeDayFile writes p (inside dayDir) and marks dayDir as thane's.
func writeDayFile(dayDir, p string, data []byte) error {
	// Mark the folder only when thane creates it: a folder that was
	// already there is not thane's to delete later.
	if _, err := os.Lstat(dayDir); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(dayDir), 0o700); err != nil {
			return err
		}
		// Mkdir, not MkdirAll: it fails if someone else made the folder
		// in the meantime, and then the folder is not marked.
		if err := os.Mkdir(dayDir, 0o700); err != nil && !os.IsExist(err) {
			return err
		} else if err == nil {
			if err := os.WriteFile(filepath.Join(dayDir, dayMarker), []byte(markerText), 0o600); err != nil {
				return err
			}
		}
	}
	return writeFileAtomic(p, data)
}

// freeReportPath returns dayDir/<name>.md, or <name>-2.md, -3 ... when
// that is taken. An error other than "does not exist" is returned.
func freeReportPath(dayDir, name string) (string, error) {
	p := filepath.Join(dayDir, name+".md")
	for i := 2; i < 10000; i++ {
		_, err := os.Lstat(p)
		if os.IsNotExist(err) {
			return p, nil
		}
		if err != nil {
			return "", err
		}
		p = filepath.Join(dayDir, fmt.Sprintf("%s-%d.md", name, i))
	}
	return "", fmt.Errorf("too many reports for %s today", name)
}

// writeIndex rebuilds dayDir/index.md from the status lines of the reports
// in it, so it also lists jobs run separately during the day.
func writeIndex(dayDir string) error {
	entries, err := os.ReadDir(dayDir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if e.Type().IsRegular() && strings.HasSuffix(n, ".md") && n != "index.md" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "# thane jobs, %s\n\n", filepath.Base(dayDir))
	if len(names) == 0 {
		b.WriteString("No reports.\n")
	} else {
		b.WriteString("| job | status | finished |\n|---|---|---|\n")
		for _, n := range names {
			status, finished := reportFields(filepath.Join(dayDir, n))
			fmt.Fprintf(&b, "| [%s](%s) | %s | %s |\n", strings.TrimSuffix(n, ".md"), n, status, finished)
		}
	}
	return writeDayFile(dayDir, filepath.Join(dayDir, "index.md"), []byte(b.String()))
}

// reportFields reads "- status:" and "- finished:" from a report's header.
func reportFields(p string) (status, finished string) {
	f, err := os.Open(p)
	if err != nil {
		return "?", ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for i := 0; i < 20 && sc.Scan(); i++ {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "- status: "); ok {
			status = v
		}
		if v, ok := strings.CutPrefix(line, "- finished: "); ok {
			finished = v
		}
	}
	if status == "" {
		status = "?"
	}
	return status, finished
}

// prune removes day folders (named YYYY-MM-DD) older than keepDays.
// keepDays < 0 keeps everything. It returns the folders removed.
func prune(reportDir string, keepDays int, now time.Time) ([]string, error) {
	if keepDays < 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(reportDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	today, _ := time.ParseInLocation(dayLayout, now.Format(dayLayout), now.Location())
	cutoff := today.AddDate(0, 0, -keepDays)
	var removed []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		d, err := time.ParseInLocation(dayLayout, e.Name(), now.Location())
		if err != nil || e.Name() != d.Format(dayLayout) {
			continue // not a day folder: never touch it
		}
		if !ownedDay(filepath.Join(reportDir, e.Name())) {
			continue // not made by thane: never touch it
		}
		if d.Before(cutoff) {
			if err := os.RemoveAll(filepath.Join(reportDir, e.Name())); err != nil {
				return removed, err
			}
			removed = append(removed, e.Name())
		}
	}
	return removed, nil
}

// size formats a byte count.
func size(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/1024)
}
