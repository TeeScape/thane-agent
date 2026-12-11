package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// protectThaneDirs registers thane's own directories with the file tools as
// sensitive (tools.AddSensitiveDir): the directory of the config file in
// use (it may hold a literal api_key), the data directory (session
// transcripts of every workspace) and the input history's directory. Reads
// there then always ask, and searches skip them. It returns warnings to
// print: when a workspace directory is the home directory, and when one
// contains thane's directories.
//
// A thane directory that contains a workspace directory (for example
// -config ./thane.json, or a config file in the home directory with thane
// started below it) is not registered: every file in the workspace would
// count as a secret, so reads would always ask and searches would skip
// everything. A warning is printed instead when the thane file itself lies
// inside the workspace.
func protectThaneDirs(ws *tools.Workspace, home, cfgPath, dataDir, histPath string) []string {
	type thaneDir struct {
		what string // for messages
		dir  string // absolute
		file string // the thane file in dir that matters ("" = all of dir)
	}
	var dirs []thaneDir
	if cfgPath != "" {
		f := absPath(cfgPath)
		dirs = append(dirs, thaneDir{"config file", filepath.Dir(f), f})
	}
	if dataDir != "" {
		dirs = append(dirs, thaneDir{"data directory", absPath(dataDir), ""})
	}
	if histPath != "" {
		f := absPath(histPath)
		dirs = append(dirs, thaneDir{"input history file", filepath.Dir(f), f})
	}
	roots := append([]string{ws.Root}, ws.Extra...)

	var warnings []string
	var registered []thaneDir
	seen := map[string]bool{}
	for _, d := range dirs {
		real := realPath(d.dir)
		if seen[tools.FoldName(real)] {
			continue
		}
		seen[tools.FoldName(real)] = true
		var holder string // a workspace directory inside d.dir
		for _, r := range roots {
			if within(real, r) {
				holder = r
				break
			}
		}
		if holder == "" {
			tools.AddSensitiveDir(d.dir)
			tools.AddSensitiveDir(real)
			registered = append(registered, d)
			continue
		}
		// Not registered; say so when thane's files are reachable.
		target := real
		if d.file != "" {
			target = realPath(d.file)
		}
		for _, r := range roots {
			if within(r, target) {
				warnings = append(warnings, fmt.Sprintf(
					"thane's %s %s is inside the workspace: the model can read it without asking",
					d.what, displayPath(home, target)))
				break
			}
			if within(target, r) {
				warnings = append(warnings, fmt.Sprintf(
					"the workspace %s is inside thane's %s: the model can read thane's files there without asking",
					displayPath(home, r), d.what))
				break
			}
		}
	}

	realHome := ""
	if home != "" && filepath.IsAbs(home) {
		realHome = realPath(home)
	}
	for _, r := range roots {
		if realHome != "" && within(r, realHome) && within(realHome, r) {
			warnings = append(warnings, "the workspace is your home directory: the model can read files across it "+
				"without asking; start thane in a project directory to narrow it")
			continue
		}
		for _, d := range registered {
			if within(r, realPath(d.dir)) {
				warnings = append(warnings, fmt.Sprintf(
					"the workspace %s contains thane's own files (%s): they are treated as secrets and always need approval",
					displayPath(home, r), displayPath(home, d.dir)))
				break
			}
		}
	}
	return warnings
}

// within reports whether path is dir or inside it. The comparison is
// caseless (tools.FoldName), as on the usual macOS and Windows file
// systems; both paths should be absolute and cleaned.
func within(dir, path string) bool {
	d := tools.FoldName(filepath.ToSlash(filepath.Clean(dir)))
	p := tools.FoldName(filepath.ToSlash(filepath.Clean(path)))
	return p == d || strings.HasPrefix(p, strings.TrimSuffix(d, "/")+"/")
}

// absPath makes p absolute (relative to the current directory).
func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

// realPath resolves the symlinks of the longest existing prefix of the
// absolute path p and appends the rest (which may not exist yet, like a
// data directory that is created on first use).
func realPath(p string) string {
	p = filepath.Clean(p)
	cur := p
	var tail []string
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// displayPath shows a path under home as "~/...".
func displayPath(home, p string) string {
	if home != "" {
		for _, h := range []string{home, realPath(home)} {
			if rest, ok := strings.CutPrefix(p, h+string(filepath.Separator)); ok {
				return "~" + string(filepath.Separator) + rest
			}
			if p == h {
				return "~"
			}
		}
	}
	return p
}
