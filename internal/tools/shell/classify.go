package shell

// assess decides whether a command looks dangerous or touches secrets, in
// which case it always needs approval, even in yolo mode.
//
// It is not a shell parser and errs on the side of caution: it prefers a
// needless question to a missed one. It is a backstop for mistakes, not a
// sandbox: a command that wants to hide what it does (variables, eval,
// inline scripts) can always do so.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/TeeScape/thane-agent/internal/tools"
)

const (
	labelDangerous = "DANGEROUS"
	labelSecrets   = "SECRETS"
)

// assess returns ("DANGEROUS"|"SECRETS", reason) when the command must
// always be approved, or ("", "") when it looks ordinary. ws may be nil.
func assess(command string, ws *tools.Workspace) (label, reason string) {
	c := newChecker(command, ws)
	if r := c.danger(); r != "" {
		return labelDangerous, r
	}
	if r := c.secrets(); r != "" {
		return labelSecrets, r
	}
	return "", ""
}

// checker holds a command split into simple commands (segments) of words.
type checker struct {
	raw      string     // the command as given
	flat     string     // quotes and backslashes removed
	folded   string     // flat, folded caselessly (CURL ... | SH runs curl and sh on macOS)
	segments [][]string // flat split at control operators and redirections
	ws       *tools.Workspace
	home     string
	// leftWorkspace: some segment changes directory to somewhere outside
	// the workspace, so relative paths are no longer harmless.
	leftWorkspace bool
}

func newChecker(command string, ws *tools.Workspace) *checker {
	c := &checker{raw: command, ws: ws}
	c.home, _ = os.UserHomeDir()
	// Removing quotes rather than parsing them mimics how bash joins quoted
	// pieces into one word ("r"m is rm) and lets the words inside quoted
	// strings be checked like any others (bash -c "rm -rf ~"). A backtick
	// becomes " $(" so that `cmd` leaves the same "$" marker as $(cmd).
	c.flat = strings.NewReplacer(`"`, "", `'`, "", `\`, "", "`", " $(").Replace(command)
	c.folded = fold(c.flat)
	for _, part := range strings.FieldsFunc(c.flat, func(r rune) bool {
		return strings.ContainsRune(";&|()<>\n\r", r)
	}) {
		if words := strings.Fields(part); len(words) > 0 {
			c.segments = append(c.segments, words)
		}
	}
	for _, seg := range c.segments {
		for _, inv := range invocations(seg) {
			if (inv.name == "cd" || inv.name == "pushd") && c.outsideDir(inv.args) {
				c.leftWorkspace = true
			}
		}
	}
	return c
}

// outsideDir reports whether `cd args` leaves the workspace.
func (c *checker) outsideDir(args []string) bool {
	target := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") || a == "-" {
			target = a
			break
		}
	}
	switch {
	case target == "" || target == "-" || target == "~" || strings.HasPrefix(target, "$"):
		return true // home, previous directory or unknown
	case target == ".." || strings.HasPrefix(target, "../"):
		return true
	}
	abs := c.expandHome(target)
	if !filepath.IsAbs(abs) {
		return false
	}
	abs = filepath.Clean(abs)
	return !c.inWorkspace(abs) && !inTempDir(abs)
}

// ligatures are the letters that the default macOS file system folds to
// several letters (Unicode full case folding): there "ﬁnd" (U+FB01) runs
// find, "ßh" runs ssh and ~/.ßh is ~/.ssh. tools.FoldName now expands them
// too; expanding them here first is kept as a second guard.
var ligatures = strings.NewReplacer("ß", "ss", "ẞ", "ss", "ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl",
	"ﬃ", "ffi", "ﬄ", "ffl", "ﬅ", "st", "ﬆ", "st")

// fold compares names the way the default macOS file system does:
// tools.FoldName after expanding ligatures.
func fold(s string) string { return tools.FoldName(ligatures.Replace(s)) }

// invocation is a program run by a segment, with the words after it.
type invocation struct {
	name string // base name of the program, folded (see invocations)
	args []string
}

// wrappers run the rest of their arguments as a command (or, for shell
// keywords and !, simply precede one).
var wrappers = setOf("sudo", "doas", "exec", "eval", "command", "builtin", "time",
	"nohup", "nice", "timeout", "xargs", "env", "stdbuf", "caffeinate", "watch",
	"then", "do", "else", "if", "elif", "while", "until", "!", "{", "}",
	// More programs that run the command after their options: without
	// them, "xcrun rm -rf ~" would hide rm from the checks.
	"xcrun", "arch", "setsid", "strace", "ltrace", "unbuffer", "ionice", "xvfb-run",
	"valgrind", "hyperfine", "screen", "systemd-run", "firejail", "unshare", "parallel", "coproc")

// execFlags introduce a command inside the arguments of another one:
// sh -c "...", find -exec ... .
var execFlags = setOf("-c", "-lc", "-ic", "-ec", "-exec", "-execdir", "-ok", "-okdir")

// invocations lists the programs a segment runs: its first word, the
// command after each wrapper (nohup, xargs, sudo, env, ...), and the command
// after -c or -exec. Variable assignments, options and numbers between a
// wrapper and its command are skipped (nice -n 10 cmd).
//
// Program names are folded with fold: the default macOS file system is
// case-insensitive and folds U+017F to s and ﬁ to fi, so "RM", "Sudo",
// "ſudo" and "ﬁnd" run rm, sudo and find.
func invocations(seg []string) []invocation {
	var out []invocation
	expect := true // the next real word names a program
	for i, w := range seg {
		if expect {
			if isAssignment(w) || strings.HasPrefix(w, "-") || isNumber(w) {
				continue
			}
			name := fold(filepath.Base(w))
			out = append(out, invocation{name: name, args: seg[i+1:]})
			expect = wrappers[name]
			continue
		}
		if execFlags[w] {
			expect = true
		}
	}
	return out
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func isAssignment(w string) bool { return assignment.MatchString(w) }

// isNumber matches counts and durations (10, 1.5, 30s), as taken by
// wrappers such as nice -n 10 and timeout 30s.
func isNumber(w string) bool {
	return w != "" && w[0] >= '0' && w[0] <= '9' && strings.Trim(w, "0123456789.smhd") == ""
}

// shortFlag reports whether w is a cluster of short options (-rf) that
// contains c.
func shortFlag(w string, c byte) bool {
	return len(w) >= 2 && w[0] == '-' && w[1] != '-' && strings.IndexByte(w[1:], c) >= 0
}

var (
	// curl ... | sh: downloaded code piped into a shell.
	pipeToShell = regexp.MustCompile(`\b(curl|wget)\b[^;&]*\|\s*(sudo\s+)?(\S*/)?(ba|z|da|k|fi)?sh\b`)
	// sh <(curl ...), bash -c "$(curl ...)", eval "$(wget ...)".
	shellFromDownload = regexp.MustCompile(`\b(sh|bash|zsh|dash|ksh|fish|eval|source)\b[^;&|]*(<\(|\$\()\s*(curl|wget)\b`)
	// :(){ :|:& };: — a function whose body pipes and backgrounds.
	forkBomb = regexp.MustCompile(`\(\)\s*\{[^}]*\|[^}]*&`)
	// Raw disk devices on macOS and Linux.
	diskDevice = regexp.MustCompile(`^/dev/(r?disk|sd|hd|vd|xvd|nvme|mmcblk|md|dm-|mapper/|loop)`)
)

// danger returns why the command is dangerous, or "".
func (c *checker) danger() string {
	switch {
	case forkBomb.MatchString(c.raw):
		return "looks like a fork bomb"
	case pipeToShell.MatchString(c.folded) || shellFromDownload.MatchString(c.folded):
		return "runs a downloaded script"
	}
	for _, seg := range c.segments {
		for _, w := range seg {
			if diskDevice.MatchString(w) {
				return "uses a raw disk device (" + w + ")"
			}
		}
		for _, inv := range invocations(seg) {
			if r := c.dangerousInvocation(inv); r != "" {
				return r
			}
		}
	}
	return ""
}

func (c *checker) dangerousInvocation(inv invocation) string {
	name, args := inv.name, inv.args
	switch {
	case name == "sudo" || name == "doas" || name == "su" || name == "pkexec":
		return "runs a command as another user (" + name + ")"
	case name == "shutdown" || name == "reboot" || name == "halt" || name == "poweroff":
		return "shuts down or restarts the machine"
	case strings.HasPrefix(name, "mkfs") || strings.HasPrefix(name, "newfs"):
		return "creates a filesystem, erasing a disk"
	case name == "diskutil":
		for _, a := range args {
			for _, verb := range []string{"erase", "zero", "random", "secureErase", "partition", "reformat"} {
				if strings.HasPrefix(a, verb) {
					return "erases or repartitions a disk (diskutil " + a + ")"
				}
			}
		}
	case name == "dd":
		for _, a := range args {
			if dev, ok := strings.CutPrefix(a, "of=/dev/"); ok && !harmlessDevice(dev) {
				return "writes directly to a device with dd"
			}
		}
	case name == "rm":
		return c.recursive(args, "rR", "recursive delete")
	case name == "chmod" || name == "chown" || name == "chgrp":
		return c.recursive(args, "R", "recursive "+name)
	case name == "find":
		return c.findDanger(args)
	case name == "git":
		return gitDanger(args)
	case name == "go":
		return goDanger(args)
	case name == "kill":
		for i, a := range args {
			if a == "-1" && i > 0 { // kill -9 -1, kill -- -1
				return "signals every process (kill -1)"
			}
		}
	}
	return ""
}

func harmlessDevice(dev string) bool {
	switch dev {
	case "null", "zero", "stdout", "stderr", "tty":
		return true
	}
	return strings.HasPrefix(dev, "fd/")
}

// recursive checks rm/chmod-style arguments: when a recursive option is
// present (--recursive, or a short-option cluster such as -rf containing
// one of shortOpts), every path argument must be harmless.
func (c *checker) recursive(args []string, shortOpts, what string) string {
	rec := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--recursive" || (len(a) >= 2 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a[1:], shortOpts)) {
			rec = true
		}
	}
	if !rec {
		return ""
	}
	afterDashes := false
	for _, a := range args {
		if a == "--" && !afterDashes {
			afterDashes = true
			continue
		}
		if strings.HasPrefix(a, "-") && !afterDashes {
			continue
		}
		if why := c.riskyTarget(a); why != "" {
			return what + " of " + why + " (" + a + ")"
		}
	}
	return ""
}

// findDanger flags find -delete or -exec run over a start path outside the
// project. Unlike rm, "find . -name '*.o' -delete" is routine, so the
// workspace itself is not a risky start path here.
func (c *checker) findDanger(args []string) string {
	acts := false
	for _, a := range args {
		if a == "-delete" || execFlags[a] {
			acts = true
		}
	}
	if !acts {
		return ""
	}
	for _, a := range args { // start paths come before the first expression
		if strings.HasPrefix(a, "-") || a == "!" {
			break
		}
		if why := c.riskyTarget(a); why != "" && why != "the whole workspace" {
			return "find -delete/-exec over " + why + " (" + a + ")"
		}
	}
	return ""
}

// riskyTarget says why acting recursively on path p would reach beyond the
// project, or returns "" when p looks like an ordinary project path.
func (c *checker) riskyTarget(p string) string {
	t := p
	for { // "dir/", "dir/*" and "dir/." all mean dir
		u := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(t, "/*"), "/."), "/")
		if u == t {
			break
		}
		t = u
	}
	if t == "" || t == "/" {
		return "the root directory"
	}
	if strings.HasPrefix(t, "~") || strings.HasPrefix(t, "$") {
		switch {
		case !strings.Contains(t, "/") && t[0] == '~':
			return "a home directory"
		case !strings.Contains(t, "/"):
			return "whatever the variable or command expands to"
		}
		expanded := c.expandHome(t)
		if expanded == t { // ~user/... or $VAR/...: somewhere unknown
			if strings.Contains(t, "..") {
				return "a path outside the workspace"
			}
			return ""
		}
		t = expanded
	}
	t = filepath.Clean(t) // "a/../.." is ".."
	switch {
	case t == "." || t == "*":
		return "the whole workspace"
	case filepath.Base(t) == ".git":
		return "a git repository"
	case t == ".." || strings.HasPrefix(t, "../"):
		return "a path outside the workspace"
	}
	if !filepath.IsAbs(t) {
		if c.leftWorkspace {
			return "a path relative to a directory outside the workspace"
		}
		return ""
	}
	switch {
	case strings.Count(t, "/") <= 1:
		return "a top-level directory"
	case c.home != "" && (t == c.home || filepath.Dir(t) == c.home):
		return "a folder of the home directory"
	case !c.inWorkspace(t) && !inTempDir(t):
		return "a path outside the workspace"
	}
	return ""
}

// expandHome replaces a leading ~, $HOME or ${HOME} by the home directory.
func (c *checker) expandHome(p string) string {
	if c.home == "" {
		return p
	}
	for _, pre := range []string{"~/", "$HOME/", "${HOME}/"} {
		if rest, ok := strings.CutPrefix(p, pre); ok {
			return filepath.Join(c.home, rest)
		}
	}
	return p
}

func (c *checker) inWorkspace(abs string) bool {
	if c.ws == nil {
		return false
	}
	for _, dir := range append([]string{c.ws.Root}, c.ws.Extra...) {
		if under(dir, abs) {
			return true
		}
	}
	return false
}

func inTempDir(abs string) bool {
	for _, dir := range []string{os.TempDir(), "/tmp", "/private/tmp", "/var/tmp", "/var/folders", "/private/var/folders"} {
		if under(dir, abs) {
			return true
		}
	}
	return false
}

// under reports whether p is dir or inside it (lexically: symlinks are not
// resolved, since Preview must not touch the filesystem).
func under(dir, p string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}

// gitDanger flags git commands that destroy work that cannot be recovered
// locally (force pushes and remote deletes, reset --hard, clean -f), and
// options that make git run a command hidden in their value or write a file
// anywhere (--upload-pack, grep -O, log --output, git -c core.pager=...,
// config --global, ...). Those always ask, even in yolo mode: the command
// they run is not visible to the rest of this checker.
//
// Long options are matched with their abbreviations (git accepts
// --open-files-in-p for --open-files-in-pager) and short ones inside
// clusters or with attached values (-Ocmd).
func gitDanger(args []string) string {
	sub, rest := "", []string(nil)
	for i := 0; i < len(args); i++ {
		a := args[i]
		// git -c name=value, --config-env name=envvar: options that run
		// commands (core.pager, core.fsmonitor, alias.x=!cmd, ...).
		val, hasVal := "", false
		switch {
		case (a == "-c" || a == "--config-env") && i+1 < len(args):
			val, hasVal = args[i+1], true
		case strings.HasPrefix(a, "--config-env="):
			val, hasVal = strings.TrimPrefix(a, "--config-env="), true
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			val, hasVal = a[2:], true
		}
		if hasVal && gitCommandConfig(val) {
			key, _, _ := strings.Cut(val, "=")
			return "sets git configuration that can run commands (git " + a + ": " + key + ")"
		}
		// git --exec-path=dir fetch runs dir/git-remote-https and the like.
		if strings.HasPrefix(a, "--exec-path=") {
			return "runs git's helper programs from another directory (git " + a + ")"
		}
		// Global options whose value may be a separate word: skip it, so
		// that "git --namespace x log --output=f" finds the subcommand log.
		if gitGlobalWithValue[a] {
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			sub, rest = fold(a), args[i+1:]
			break
		}
	}
	switch sub {
	case "push":
		for _, a := range rest {
			if strings.HasPrefix(a, "--force") || a == "--delete" || a == "--mirror" ||
				shortFlag(a, 'f') || shortFlag(a, 'd') ||
				(len(a) > 1 && (a[0] == '+' || a[0] == ':')) {
				return "rewrites or deletes remote history (git push " + a + ")"
			}
			if longOpt(a, "--receive-pack") || longOpt(a, "--exec") {
				return "runs the command given to " + a + " (git push)"
			}
		}
	case "fetch", "pull", "clone", "ls-remote":
		for _, a := range rest {
			// clone and ls-remote take -u <upload-pack>; fetch's -u is
			// harmless but asking about it costs little.
			if longOpt(a, "--upload-pack") || shortFlag(a, 'u') {
				return "runs the command given to " + a + " (git " + sub + ")"
			}
		}
		if sub == "clone" {
			for i, a := range rest {
				val := ""
				switch {
				case (a == "-c" || a == "--config") && i+1 < len(rest):
					val = rest[i+1]
				case strings.HasPrefix(a, "--config="):
					val = strings.TrimPrefix(a, "--config=")
				case strings.HasPrefix(a, "-c") && len(a) > 2:
					val = a[2:]
				case longOpt(a, "--template"):
					return "installs hooks from a template directory (git clone " + a + ")"
				}
				if val != "" && gitCommandConfig(val) {
					return "sets git configuration that can run commands (git clone " + a + ")"
				}
			}
		}
	case "init":
		for _, a := range rest {
			if longOpt(a, "--template") {
				return "installs hooks from a template directory (git init " + a + ")"
			}
		}
	case "rebase":
		for _, a := range rest {
			if longOpt(a, "--exec") || shortFlag(a, 'x') {
				return "runs the command given to " + a + " (git rebase)"
			}
		}
	case "grep":
		for _, a := range rest {
			if longOpt(a, "--open-files-in-pager") || shortFlag(a, 'O') {
				return "runs the command given to " + a + " (git grep)"
			}
		}
	case "diff", "log", "show", "whatchanged", "reflog", "format-patch", "diff-tree", "diff-index",
		"diff-files", "range-diff":
		for _, a := range rest {
			if longOpt(a, "--output") {
				return "writes its output to a file anywhere (git " + sub + " " + a + ")"
			}
		}
	case "archive":
		for _, a := range rest {
			if longOpt(a, "--exec") {
				return "runs the command given to " + a + " (git archive)"
			}
			if longOpt(a, "--output") || shortFlag(a, 'o') {
				return "writes its output to a file anywhere (git archive " + a + ")"
			}
		}
	case "submodule":
		for _, a := range rest {
			if a == "foreach" {
				return "runs a command in every submodule (git submodule foreach)"
			}
		}
	case "bisect":
		if len(rest) > 0 && rest[0] == "run" {
			return "runs a command for every bisection step (git bisect run)"
		}
	case "difftool":
		for _, a := range rest {
			if longOpt(a, "--extcmd") || shortFlag(a, 'x') {
				return "runs the command given to " + a + " (git difftool)"
			}
		}
	case "filter-branch":
		return "rewrites history and runs the filter commands given to it (git filter-branch)"
	case "config":
		return gitConfigDanger(rest)
	case "reset":
		for _, a := range rest {
			if a == "--hard" {
				return "discards uncommitted changes (git reset --hard)"
			}
		}
	case "clean":
		for _, a := range rest {
			if a == "--force" || shortFlag(a, 'f') {
				return "deletes untracked files (git clean " + a + ")"
			}
		}
	}
	return ""
}

// gitGlobalWithValue are git's options before the subcommand that take a
// separate value (git -C dir, git --namespace name, ...).
var gitGlobalWithValue = setOf("-C", "-c", "--git-dir", "--work-tree", "--config-env",
	"--namespace", "--super-prefix", "--attr-source")

// gitConfigDanger flags git config writing configuration outside the
// project (--global, --system, --file) and setting an option that runs a
// command (core.fsmonitor, core.pager, alias.*, ...), which every later git
// command, including ones approved with "always", would then run. Writing
// .git directly is DANGEROUS for the same reason (see the write tool).
func gitConfigDanger(args []string) string {
	var words []string
	for _, a := range args {
		if longOpt(a, "--global") || longOpt(a, "--system") || longOpt(a, "--file") || shortFlag(a, 'f') {
			return "uses git configuration outside the project (git config " + a + ")"
		}
		if !strings.HasPrefix(a, "-") {
			words = append(words, a)
		}
	}
	if len(words) > 0 && words[0] == "set" { // git config set <name> <value>
		words = words[1:]
	}
	if len(words) >= 2 && gitCommandConfig(words[0]) {
		return "sets git configuration that can run commands (git config " + words[0] + ")"
	}
	return ""
}

// gitCommandPrefixes are configuration keys (folded) whose value git may
// run as a command or that redirect where git connects: core.pager,
// core.fsmonitor, core.sshCommand, core.hooksPath, alias.x=!cmd,
// diff.<driver>.command, filter.<x>.clean, credential.helper, include.path,
// protocol.ext.allow, url.<x>.insteadOf, ...
var gitCommandPrefixes = []string{"core.", "alias.", "pager.", "diff.", "difftool.", "merge.",
	"mergetool.", "filter.", "sequence.editor", "gpg.", "credential.", "include.", "includeif.",
	"uploadpack.", "remote.", "protocol.", "url.", "http.", "submodule.", "init.templatedir",
	"interactive.difffilter", "web.browser", "browser.", "man.", "hook.", "sendemail.", "instaweb.",
	"safe."}

// gitCommandConfig reports whether kv ("name=value" or "name") sets a git
// option listed in gitCommandPrefixes. Names are caseless in git.
func gitCommandConfig(kv string) bool {
	name, _, _ := strings.Cut(kv, "=")
	name = fold(name)
	for _, p := range gitCommandPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// longOpt reports whether a is the long option full, an abbreviation of it
// (git and GNU getopt accept unambiguous prefixes) or either with an
// attached "=value".
func longOpt(a, full string) bool {
	name, _, _ := strings.Cut(a, "=")
	return len(name) > 2 && strings.HasPrefix(name, "--") && strings.HasPrefix(full, name)
}

// goDanger flags go env -w: it changes Go's saved settings (GOFLAGS=
// -toolexec=..., CC=...), which every later go command obeys, including
// ones approved with "always".
func goDanger(args []string) string {
	if len(args) == 0 || fold(args[0]) != "env" {
		return ""
	}
	for _, a := range args[1:] {
		// go's flag package accepts -w, --w and -w=true.
		name, _, _ := strings.Cut(a, "=")
		if name == "-w" || name == "--w" {
			return "changes Go's saved settings, which later go commands use (go env " + a + ")"
		}
	}
	return ""
}

// secretPrinters are commands whose job is to print a credential. The
// words after the program match in order but need not be adjacent, so
// options before or between them (security -q find-generic-password,
// git -c x=y credential fill) do not hide them. A trailing "*" matches any
// word with that prefix. Words are compared folded.
var secretPrinters = [][]string{
	{"security", "find-generic-password"},
	{"security", "find-internet-password"},
	{"security", "dump-keychain"},
	{"security", "export"},
	{"gh", "auth", "token"},
	{"gh", "auth", "status", "--show-token"},
	{"gh", "auth", "status", "-t"},
	{"gcloud", "auth", "print-access-token"},
	{"gcloud", "auth", "print-identity-token"},
	{"aws", "configure", "export-credentials"},
	{"kubectl", "config", "view", "--raw"},
	{"kubectl", "get", "secret*"},
	{"git", "credential", "fill"},
	{"git", "credential-*", "get"}, // credential-osxkeychain, -store, -cache, ...
	{"git-credential-*", "get"},
}

// printsSecret reports whether inv matches the secretPrinters entry p.
func printsSecret(inv invocation, p []string) bool {
	match := func(w, pat string) bool {
		if pre, ok := strings.CutSuffix(pat, "*"); ok {
			return strings.HasPrefix(w, pre)
		}
		return w == pat
	}
	if !match(inv.name, p[0]) {
		return false
	}
	next := 1
	for _, a := range inv.args {
		if next < len(p) && match(fold(a), p[next]) {
			next++
		}
	}
	return next == len(p)
}

var (
	// $VAR and ${VAR} references.
	varRef = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`)
	// /proc/<pid>/environ holds a process's environment.
	procEnviron = regexp.MustCompile(`/proc/[^/\s]+/environ`)
)

// secrets returns why the command touches secrets, or "".
func (c *checker) secrets() string {
	for _, seg := range c.segments {
		for _, w := range seg {
			if secretFile(w) {
				return "touches a file that may hold secrets (" + w + ")"
			}
		}
		for _, inv := range invocations(seg) {
			if r := secretInvocation(inv); r != "" {
				return r
			}
		}
	}
	for _, m := range varRef.FindAllStringSubmatch(c.raw, -1) {
		if secretVarName(m[1]) {
			return "reads the secret variable $" + m[1]
		}
	}
	if procEnviron.MatchString(c.raw) {
		return "reads a process environment"
	}
	return ""
}

func secretInvocation(inv invocation) string {
	options := 0
	for _, a := range inv.args {
		if strings.HasPrefix(a, "-") {
			options++
		}
	}
	switch inv.name {
	case "printenv":
		return "prints environment variables"
	case "env":
		// With a command after it, env just runs that command.
		if envPrints(inv.args) {
			return "prints the environment"
		}
	case "set":
		if len(inv.args) == 0 {
			return "prints all shell variables"
		}
	case "export", "declare", "typeset", "readonly", "local":
		// export -p, declare -x, bare export: list variables.
		if options == len(inv.args) && inv.name != "local" {
			return "prints the environment"
		}
		// declare -p OPENAI_API_KEY prints the value like echo $OPENAI_API_KEY
		// would; export GITHUB_TOKEN=... handles one too. declare -p
		// ${!OPENAI*} names its variables at run time.
		for _, a := range inv.args {
			if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+") {
				continue
			}
			if strings.HasPrefix(a, "$") {
				return "prints variables chosen at run time (" + inv.name + " " + a + ")"
			}
			if name, _, _ := strings.Cut(a, "="); secretVarName(name) {
				return "prints or sets the secret variable " + name
			}
		}
	}
	for _, p := range secretPrinters {
		if printsSecret(inv, p) {
			return "prints a credential (" + strings.Join(p, " ") + ")"
		}
	}
	return ""
}

// envPrints reports whether env with these arguments prints the
// environment rather than running a command: they are only options, the
// values of -u NAME, -C DIR and -P PATH (env -u PATH prints everything
// else), and assignments.
func envPrints(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "-S") || strings.HasPrefix(a, "--split-string"):
			return false // env -S 'cmd args' runs cmd
		case a == "-u" || a == "--unset" || a == "-C" || a == "--chdir" || a == "-P":
			i++ // skip the value
		case strings.HasPrefix(a, "-") || isAssignment(a):
		default:
			return false
		}
	}
	return true
}

// secretNameSuffixes mark variable names that likely hold credentials
// (OPENAI_API_KEY, GITHUB_TOKEN, DB_PASSWORD, ...).
var secretNameSuffixes = []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "CREDENTIALS"}

func secretVarName(name string) bool {
	for _, part := range strings.Split(strings.ToUpper(name), "_") {
		for _, s := range secretNameSuffixes {
			if strings.HasSuffix(part, s) {
				return true
			}
		}
	}
	return false
}

// extraSecretNames complement tools.IsSensitive for shell use: histories
// and shell start-up files often contain tokens.
var extraSecretNames = setOf(".bash_history", ".zsh_history", ".sh_history", ".python_history",
	".psql_history", ".mysql_history", ".node_repl_history",
	".bashrc", ".bash_profile", ".profile", ".zshrc", ".zprofile", ".zshenv", ".zlogin",
	// Global git configuration may hold tokens (url.<x>.insteadOf), and
	// writing it plants commands every later git command runs
	// (core.fsmonitor), like .git/config, which tools.IsSensitive covers.
	".gitconfig")

// extraSecretDirs are folded (see fold), like the paths compared with them.
var extraSecretDirs = []string{"/.config/gh/", "/.config/thane/", "/library/keychains/", "/.password-store/",
	"/.config/git/"}

// secretFile reports whether a word names, or contains a part naming, a
// file that likely holds secrets: "--env-file=.env", "-d @.env" and
// "~/.ssh:/root/.ssh" all count.
func secretFile(w string) bool {
	for _, part := range strings.FieldsFunc(w, func(r rune) bool { return r == '=' || r == ':' || r == ',' }) {
		part = strings.TrimPrefix(part, "@") // curl -d @file
		globless := strings.Map(func(r rune) rune {
			if strings.ContainsRune("*?[]{}", r) {
				return -1
			}
			return r
		}, part)
		for _, p := range []string{part, globless} {
			if p == "" {
				continue
			}
			if !strings.HasPrefix(p, "/") {
				p = "/" + p // so that ".ssh/x" matches IsSensitive's "/.ssh/"
			}
			// Compare caselessly: on the default macOS file system
			// ~/.SSH/ID_RSA, ~/.ſsh/id_rſa (U+017F) and ~/.ßh/id_rsa are
			// ~/.ssh/id_rsa. tools.IsSensitive folds one rune to one rune
			// by itself; ligatures are expanded here. The cleaned form
			// catches ".git/./config" and ".ssh//id_rsa".
			p = ligatures.Replace(p)
			for _, q := range []string{p, filepath.Clean(p)} {
				folded := fold(q)
				if tools.IsSensitive(q) || extraSecretNames[filepath.Base(folded)] {
					return true
				}
				for _, d := range extraSecretDirs {
					if strings.Contains(folded+"/", d) {
						return true
					}
				}
			}
		}
	}
	return false
}
