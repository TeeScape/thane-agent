package lineedit

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestHistoryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "thane", "nested", "history")
	h, err := loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"one", "one", "two\nlines", "", "   ", " secret token", "three", "two\nlines"} {
		h.add(line)
	}
	want := []string{"one", "two\nlines", "three", "two\nlines"}
	if !reflect.DeepEqual(h.entries, want) {
		t.Fatalf("entries %q, want %q", h.entries, want)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(path))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", dst.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "secret") {
		t.Error("a line starting with a space was saved")
	}

	h2, err := loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h2.entries, want) {
		t.Errorf("reloaded %q", h2.entries)
	}
	// No temporary files are left behind.
	if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
		t.Errorf("directory has %d entries", len(ents))
	}
}

func TestHistoryLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	h, _ := loadHistory(path)
	for i := 0; i < maxHistory+50; i++ {
		h.entries = append(h.entries, fmt.Sprint("old ", i))
	}
	h.add("newest")
	if len(h.entries) != maxHistory || h.entries[maxHistory-1] != "newest" || h.entries[0] != "old 51" {
		t.Fatalf("len %d first %q last %q", len(h.entries), h.entries[0], h.entries[len(h.entries)-1])
	}
	h2, _ := loadHistory(path)
	if len(h2.entries) != maxHistory {
		t.Errorf("reloaded %d entries", len(h2.entries))
	}
}

func TestHistoryLoadEdgeCases(t *testing.T) {
	dir := t.TempDir()

	h, err := loadHistory("")
	if err != nil || len(h.entries) != 0 {
		t.Fatalf("empty path: %v %v", h, err)
	}
	h.add("kept in memory")
	if len(h.entries) != 1 {
		t.Error("in-memory history")
	}

	h, err = loadHistory(filepath.Join(dir, "missing"))
	if err != nil || len(h.entries) != 0 {
		t.Fatalf("missing file: %v %v", h, err)
	}

	// Corrupt lines are skipped; a readable-by-others file is tightened.
	path := filepath.Join(dir, "hist")
	os.WriteFile(path, []byte("\"good\"\nnot json\n{\"x\":1}\n\"\"\n\"also good\"\n"), 0o644)
	h, err = loadHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.entries, []string{"good", "also good"}) {
		t.Errorf("entries %q", h.entries)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}

	// A directory where the file should be is an error.
	if _, err := loadHistory(dir); err == nil {
		t.Error("reading a directory as history should fail")
	}
}
