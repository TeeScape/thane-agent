//go:build unix

package fstools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// A FIFO must be refused, not opened: opening it would block forever.
func TestSpecialFilesRefused(t *testing.T) {
	e := newEnv(t)
	if err := syscall.Mkfifo(filepath.Join(e.root, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	e.put("a.txt", "needle\n")
	calls := []struct {
		tool string
		args args
	}{
		{"read_file", args{"path": "pipe"}},
		{"grep", args{"pattern": "x", "path": "pipe"}},
		{"write_file", args{"path": "pipe", "content": "x"}},
		{"grep", args{"pattern": "needle"}},
		{"list_dir", args{}},
	}
	// Run the calls on another goroutine so a blocking open fails the test
	// instead of hanging it; check the results here.
	results := make(chan []tools.Result, 1)
	go func() {
		var rs []tools.Result
		for _, c := range calls {
			rs = append(rs, e.tools[c.tool].Run(context.Background(), js(c.args)))
		}
		results <- rs
	}()
	var rs []tools.Result
	select {
	case rs = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("a tool blocked on a FIFO")
	}
	for i := 0; i < 3; i++ {
		if !rs[i].IsError {
			t.Errorf("%s on a FIFO: %q", calls[i].tool, rs[i].Output)
		}
		contains(t, rs[i].Output, "not a regular file")
	}
	contains(t, rs[3].Output, "a.txt:1: needle")
	contains(t, rs[4].Output, "pipe  (special file)")
}

// The opens themselves never wait for a FIFO writer, so a FIFO swapped in
// after the Lstat type check (which a test cannot time reliably) cannot
// hang a tool either: openNoBlock returns at once and the callers refuse
// what they opened.
func TestOpenNoBlockFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	type res struct {
		openErr, dirErr, namesErr, readDirErr error
	}
	done := make(chan res, 1)
	go func() {
		var r res
		f, err := openNoBlock(fifo)
		if err == nil {
			f.Close()
		}
		r.openErr = err
		_, r.dirErr = openDir(fifo)
		_, r.namesErr = readDirNames(fifo)
		_, r.readDirErr = readDir(fifo)
		done <- r
	}()
	select {
	case r := <-done:
		if r.openErr != nil {
			t.Errorf("openNoBlock: %v", r.openErr)
		}
		for _, err := range []error{r.dirErr, r.namesErr, r.readDirErr} {
			if err == nil || !strings.Contains(err.Error(), "not a directory") {
				t.Errorf("directory read of a FIFO: %v", err)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}
	// Regular files and directories still read normally through it.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, _, err := readCapped(filepath.Join(dir, "a.txt"), "a.txt", 100)
	if err != nil || string(data) != "hello" {
		t.Fatalf("readCapped: %q %v", data, err)
	}
	names, err := readDirNames(dir)
	if err != nil || len(names) != 2 {
		t.Fatalf("readDirNames: %q %v", names, err)
	}
}
