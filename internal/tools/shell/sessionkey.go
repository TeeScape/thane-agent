package shell

// sessionKey decides what "always allow for this session" covers. When a
// command is not obviously simple, the key is the exact command.

import (
	"path/filepath"
	"regexp"
	"strings"
)

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// compoundChars make a command compound: separators, pipes, background jobs,
// subshells, command substitution, redirections and line breaks.
const compoundChars = ";&|()<>`\n\r"

// plainWord matches a program, subcommand or target name that contains no
// shell syntax (no quotes, $, globs, ~, =, ...).
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./+:@-]*$`)

// optionWord matches an option without a value and without shell syntax
// (-la, -n5, --stat). Other option words get the exact key.
var optionWord = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9_.+:@,%/-]*$`)

// pythonName matches python, python3, python3.12, ...
var pythonName = regexp.MustCompile(`^python[0-9.]*$`)

// subcommandTools take a subcommand that becomes part of the key
// ("bash:git status").
var subcommandTools = setOf("git", "go", "npm", "pnpm", "yarn", "cargo", "make",
	"gmake", "docker", "kubectl", "pip", "pip3", "uv")

// makeTools take targets, not subcommands: "make run x" is two targets.
var makeTools = setOf("make", "gmake")

// runSubcommands of those tools start a named script or program, which also
// becomes part of the key ("bash:npm run test", "bash:uv run pytest").
var runSubcommands = setOf("run", "exec", "x", "dlx")

// runners execute other programs or inline code given in their arguments,
// so a key naming only the program would cover anything at all. Their key
// is always the exact command.
var runners = setOf(
	"env", "sudo", "doas", "su", "exec", "eval", "command", "builtin", "time",
	"nohup", "nice", "timeout", "xargs", "watch", "strace", "ltrace", "chroot",
	"setsid", "stdbuf", "script", "parallel", "ssh",
	"sh", "bash", "zsh", "dash", "ksh", "fish", "csh", "tcsh", "source", ".",
	"find", "awk", "gawk", "mawk", "nawk", "sed", "perl", "ruby", "node", "deno",
	"bun", "php", "lua", "osascript", "npx", "pnpx", "bunx", "uvx", "pipx",
	"vi", "vim", "nvim", "ex", "emacs",
	// More programs that run the command in their arguments
	// (caffeinate -i sh -c ..., xcrun sh ..., screen -dm cmd) ...
	"caffeinate", "xcrun", "arch", "flock", "unbuffer", "ionice", "taskset", "chrt",
	"prlimit", "numactl", "nsenter", "unshare", "runuser", "sg", "systemd-run",
	"sandbox-exec", "firejail", "bwrap", "xvfb-run", "valgrind", "gdb", "lldb",
	"hyperfine", "entr", "tmux", "screen", "coproc", "trap",
	"poetry", "pipenv", "conda", "pdm", "hatch", "bundle", "direnv", "mise", "asdf",
	"nix-shell",
	// ... interpreters that run the script or code named in their arguments
	// (like node and ruby above; python is handled in sessionKey) ...
	"java", "swift", "kotlin", "scala", "groovy", "dotnet", "elixir", "erl", "escript",
	"racket", "guile", "dart", "r", "rscript", "julia", "luajit", "tclsh", "wish",
	"expect", "pwsh", "powershell", "tsx", "ts-node", "irb", "jshell", "ipython", "pypy",
	"pypy3", "jupyter",
	// ... and programs that open, or install and run, what their arguments
	// name (open x.command runs it; brew and gem run package code).
	"open", "brew", "gem",
)

// pythonRunModules run the script, module or code named in their arguments
// (python -m cProfile x.py, python -m pickle x.pkl): their key is always the
// exact command, as for python with -c.
var pythonRunModules = setOf("cprofile", "profile", "pdb", "trace", "timeit", "doctest",
	"runpy", "code", "pydoc", "inspect", "pickle", "idlelib")

// sessionKey returns what "always allow" covers for command. A simple
// command gets "bash:" + its program (+ subcommand for the tools above, +
// "-m module" or the script for python); anything else gets "bash:" + the
// exact command, so that allowing `go test` never covers `go test; rm -rf ~`.
//
// A short key only covers arguments that cannot change what runs or where
// output goes. For the subcommand tools that means plain words and the
// options listed in safeFlags (an allowlist: git accepts abbreviations
// such as --open-files-in-p and attached values such as -O<cmd>, so a list
// of bad options could never be complete). For other programs it means no
// option with a value (--pre=cmd), none of a few known options that run a
// program (rg --pre cmd), and nothing bash could expand into an option ($,
// a leading glob or brace). Anything else gets the exact key.
//
// Program and subcommand names are compared caselessly (fold): on the
// default macOS file system "GIT", "ſh" (U+017F) and "ﬁnd" (U+FB01) run
// git, sh and find.
func sessionKey(command string) string {
	command = strings.TrimSpace(command)
	exact := "bash:" + command
	if strings.ContainsAny(command, compoundChars) {
		return exact
	}
	words, ok := splitWords(command)
	// A leading VAR=value fails plainWord, so commands with environment
	// prefixes (GIT_SSH_COMMAND=... git fetch) get the exact key too.
	if !ok || len(words) == 0 || words[0].quoted || !plainWord.MatchString(words[0].text) {
		return exact
	}
	prog := words[0].text
	name := fold(filepath.Base(prog))
	args := words[1:]
	switch {
	case runners[name]:
		return exact
	case subcommandTools[name]:
		if key, ok := subcommandKey(prog, name, args); ok {
			return key
		}
		return exact
	case pythonName.MatchString(name):
		// The module or the script is part of the key: approving one script
		// must not approve every other one ("bash:python3 scripts/check.py").
		// -c code, -i and other options: exact key.
		key, rest, target := "bash:"+prog, args, ""
		switch {
		case len(args) == 0:
		case len(args) >= 2 && !args[0].quoted && args[0].text == "-m" && isKeyWord(args[1]):
			mod := fold(args[1].text)
			switch {
			case pythonRunModules[mod]:
				return exact
			case subcommandTools[mod]:
				// python -m pip install x is pip install x: same rules,
				// key "bash:python3 -m pip install".
				if key, ok := subcommandKey(prog+" -m "+args[1].text, mod, args[2:]); ok {
					return key
				}
				return exact
			}
			key += " -m " + args[1].text
			rest, target = args[2:], args[1].text
		case isKeyWord(args[0]):
			key += " " + args[0].text
			rest, target = args[1:], filepath.Base(args[0].text)
		default:
			return exact
		}
		if !plainArgs(rest, fold(target)) {
			return exact
		}
		return key
	}
	if !plainArgs(args, name) {
		return exact
	}
	return "bash:" + prog
}

// subcommandKey is sessionKey for the subcommand tools. ok is false when
// the key must be the exact command.
func subcommandKey(prog, name string, args []word) (key string, ok bool) {
	if len(args) == 0 {
		return "bash:" + prog, true
	}
	// An option before the subcommand (git -c ..., make -C dir) can change
	// what runs: exact key.
	if !isKeyWord(args[0]) {
		return "", false
	}
	sub := args[0].text
	subName := fold(sub)
	if alwaysExact[name+" "+subName] {
		return "", false
	}
	key = "bash:" + prog + " " + sub
	rest := args[1:]
	if runSubcommands[subName] && !makeTools[name] && len(rest) > 0 {
		target := rest[0]
		if !isKeyWord(target) {
			return "", false
		}
		// A target that itself runs whatever its arguments say (uv run
		// bash ..., npm exec node ...) or takes a subcommand: exact key.
		tname := fold(filepath.Base(target.text))
		if runners[tname] || pythonName.MatchString(tname) || subcommandTools[tname] {
			return "", false
		}
		// The words after the target go to it, or (npm run) to the tool
		// and the script. Treat them like a plain command's arguments, and
		// refuse a runner among them (docker exec ctr sh -c ...).
		if !plainArgs(rest[1:], name, tname) {
			return "", false
		}
		for _, w := range rest[1:] {
			if b := fold(filepath.Base(w.text)); runners[b] || pythonName.MatchString(b) {
				return "", false
			}
			// go run main.go x.go compiles x.go into the program too.
			if name == "go" && strings.HasSuffix(fold(w.text), ".go") {
				return "", false
			}
		}
		return key + " " + target.text, true
	}
	safe := safeFlags[name+" "+subName]
	if safe == nil {
		safe = safeFlags[name+" *"] // make: any target
	}
	// How many words that are not options may follow: -1 for any number.
	// A package to install runs its own install code (npm postinstall,
	// setup.py), so approving "npm install" must not approve
	// "npm install <anything>"; "uv pip" takes one, pip's subcommand.
	positional := -1
	switch {
	case installSubcommands[name+" "+subName]:
		positional = 0
	case name == "uv" && subName == "pip":
		positional = 1
	}
	nested := nestedRunners[name+" "+subName]
	for _, w := range rest {
		if !safeArg(w, safe) {
			return "", false
		}
		if strings.HasPrefix(w.text, "-") && w.text != "-" {
			continue
		}
		// make test deploy runs the deploy target too; make test -j 8 is
		// fine.
		if makeTools[name] && strings.Trim(w.text, "0123456789") != "" {
			return "", false
		}
		// docker compose exec app cmd, docker container run img cmd
		if nested[fold(w.text)] {
			return "", false
		}
		if positional == 0 {
			return "", false
		}
		positional--
	}
	return key, true
}

// isKeyWord reports whether w can be part of a key: an unquoted plain word
// that is not an option.
func isKeyWord(w word) bool {
	return !w.quoted && plainWord.MatchString(w.text) && !strings.HasPrefix(w.text, "-")
}

// safeArg reports whether w, an argument after a tool's subcommand, leaves
// the short key valid: a word bash passes on unchanged that is not an
// assignment (make test SHELL=/x runs /x), or an option in safe.
func safeArg(w word, safe map[string]bool) bool {
	t := w.text
	if w.expands || w.glob == 0 {
		return false
	}
	if !strings.HasPrefix(t, "-") || t == "-" {
		return !strings.Contains(t, "=")
	}
	if w.glob >= 0 {
		return false
	}
	name, _, _ := strings.Cut(t, "=")
	return allowedFlag(safe, name)
}

// allowedFlag looks name up in an allowlist. An entry ending in "#" also
// matches the option followed by digits: "-j#" matches -j and -j8, "-#"
// matches -5 (git log -5).
func allowedFlag(safe map[string]bool, name string) bool {
	if safe[name] || safe[name+"#"] {
		return true
	}
	d := strings.TrimRight(name, "0123456789")
	return d != name && safe[d+"#"]
}

// plainArgs reports whether args, the arguments of a program without a
// subcommand allowlist, leave the short key valid. Any of progs' known
// command-running options (execOptions) makes it false.
func plainArgs(args []word, progs ...string) bool {
	for i, w := range args {
		t := w.text
		// $ and leading globs or braces can expand to option words that
		// are not visible here; "=" carries a value (--pre=cmd, dd of=,
		// make-style VAR=value).
		if w.expands || w.glob == 0 || strings.Contains(t, "=") {
			return false
		}
		for _, p := range progs {
			if exactWords[p][fold(t)] {
				return false
			}
		}
		opt := ""
		switch {
		case t == "--" || t == "-":
		case strings.HasPrefix(t, "-"):
			if w.glob >= 0 || !optionWord.MatchString(t) {
				return false
			}
			opt = t
		case i == 0:
			// tar xIf cmd ...: an old-style first argument holds options.
			opt = "-" + t
		}
		if opt == "" {
			continue
		}
		for _, p := range progs {
			if (opt == t || oldStyleOptions[p]) && execOption(p, opt) {
				return false
			}
		}
	}
	return true
}

// execOption reports whether opt is one of prog's execOptions. Long
// options also match their abbreviations (GNU getopt accepts --compress
// for --compress-program); a one-letter short option matches anywhere in
// a cluster (-xIcmd).
func execOption(prog, opt string) bool {
	for _, o := range execOptions[prog] {
		switch {
		case strings.HasPrefix(o, "--"):
			if len(opt) > 2 && strings.HasPrefix(opt, "--") && strings.HasPrefix(o, opt) {
				return true
			}
		case len(o) == 2:
			if len(opt) >= 2 && opt[0] == '-' && opt[1] != '-' && strings.IndexByte(opt[1:], o[1]) >= 0 {
				return true
			}
		default: // multi-letter short option such as zip -TT
			if strings.HasPrefix(opt, o) {
				return true
			}
		}
	}
	return false
}

// word is one word of a simple command, after quote removal.
type word struct {
	text    string
	quoted  bool // some part was quoted or escaped
	expands bool // has a $ outside single quotes: its value is unknown
	glob    int  // index in text of the first unquoted * ? [ or {, or -1
}

// splitWords splits a command that contains none of compoundChars into
// words the way bash does: at unquoted blanks (space and tab only), with
// quotes and backslashes removed, so that "--out"put and \-O are seen as
// the options they are. ok is false for an unterminated quote.
func splitWords(s string) (words []word, ok bool) {
	var b strings.Builder
	cur := word{glob: -1}
	started := false
	end := func() {
		if started {
			cur.text = b.String()
			words = append(words, cur)
		}
		b.Reset()
		cur = word{glob: -1}
		started = false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' {
			end()
			continue
		}
		started = true
		switch c {
		case '\\':
			cur.quoted = true
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
		case '\'':
			cur.quoted = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case '"':
			cur.quoted = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				switch s[i] {
				case '$':
					cur.expands = true
				case '\\':
					if i+1 < len(s) && strings.IndexByte("$`\"\\", s[i+1]) >= 0 {
						i++
					}
				}
				b.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, false
			}
		case '$':
			cur.expands = true
			b.WriteByte(c)
		case '*', '?', '[', '{':
			if cur.glob < 0 {
				cur.glob = b.Len()
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	end()
	return words, true
}
