package shell

// Tables for sessionKey. Names are folded (lower case).

import "strings"

// flags builds an allowlist from space-separated groups of option names.
func flags(groups ...string) map[string]bool {
	m := map[string]bool{}
	for _, g := range groups {
		for _, f := range strings.Fields(g) {
			m[f] = true
		}
	}
	return m
}

// alwaysExact subcommands run programs named in their arguments or in
// configuration, or change configuration that later commands obey (git
// config core.fsmonitor, npm config set script-shell, kubectl config
// use-context): their key is always the exact command.
var alwaysExact = setOf(
	"git config", "git submodule", "git bisect", "git rebase", "git filter-branch",
	"git filter-repo", "git difftool", "git mergetool", "git daemon", "git archive",
	"git credential", "git hook", "git send-email", "git instaweb", "git upload-pack",
	"git receive-pack",
	"npm config", "npm set", "pnpm config", "yarn config", "yarn set",
	"pip config", "pip3 config", "cargo config", "kubectl config", "uv tool",
	// git clone and git worktree add write a checkout of any content to any
	// new directory (git clone <url> ~/.config/git plants a global git
	// config); go tool and yarn node run the tool or script named after
	// them; npm explore and yarn global run commands or install packages;
	// docker and kubectl exec (and kubectl run, debug, attach, cp) run any
	// command in a container named after them.
	"git clone", "git worktree", "go tool", "yarn node", "yarn global", "npm explore",
	"docker exec", "kubectl exec", "kubectl run", "kubectl debug", "kubectl attach",
	"kubectl cp",
)

// installSubcommands install the packages named after them, which runs the
// packages' own code (npm lifecycle scripts, setup.py, build.rs, create-*
// initializers): they keep the short key only with no package named.
var installSubcommands = setOf(
	"npm install", "npm i", "npm add", "npm link", "npm init", "npm create",
	"pnpm install", "pnpm i", "pnpm add", "pnpm link", "pnpm create",
	"yarn add", "yarn install", "yarn create",
	"pip install", "pip3 install", "pip download", "pip3 download", "pip wheel", "pip3 wheel",
	"uv add", "cargo install",
)

// nestedRunners: subcommands whose own subcommands run any command in a
// container (docker compose exec app cmd): the key is exact when one of
// these words follows.
var nestedRunners = map[string]map[string]bool{
	"docker compose":   setOf("run", "exec"),
	"docker container": setOf("run", "exec"),
}

// Option groups shared below. None of them runs a program, reads a file
// outside the project or writes one: git's --output (writes a file),
// --ext-diff and --textconv (run configured programs), --no-index (reads
// any file), -O (grep: runs a pager command), -u/--upload-pack, -c/--config
// and --template are deliberately missing.
const (
	gitPrint = "-p --patch -s --no-patch -u --stat --shortstat --numstat --dirstat --name-only " +
		"--name-status --raw --summary --oneline --graph --decorate --no-decorate --format --pretty " +
		"--abbrev-commit --no-abbrev-commit --abbrev --date --relative-date --all --branches --tags " +
		"--remotes --reverse --first-parent --no-merges --merges --follow --full-history --left-right " +
		"--cherry-pick --cherry-mark --since --until --after --before --author --committer --grep " +
		"-i --regexp-ignore-case --all-match --invert-grep -n# --max-count --skip -# --color --no-color " +
		"--word-diff --color-words --cached --staged --check -w --ignore-all-space -b " +
		"--ignore-space-change --ignore-blank-lines --minimal --patience --histogram -M " +
		"--find-renames --no-renames -U# --unified --no-ext-diff --no-textconv --exit-code --quiet " +
		"-q -z --merge-base --"
	gitGrep = "-n --line-number -i --ignore-case -l --files-with-matches -L --files-without-match " +
		"-c --count -w --word-regexp -v --invert-match -e -E --extended-regexp -F --fixed-strings " +
		"-P --perl-regexp -G --basic-regexp -h -H -I --cached --untracked --full-name --max-depth " +
		"-r --recursive --no-recursive -q --quiet --heading --break --column -o --only-matching " +
		"-A# -B# -C# --context --after-context --before-context -W --function-context -p " +
		"--show-function --and --or --not --all-match -z --null --name-only --color --no-color --"
	gitFetch = "--all --prune -p --prune-tags -P --tags -t --no-tags -n --dry-run -q --quiet -v " +
		"--verbose --depth --deepen --shallow-since --unshallow --progress --no-progress --atomic " +
		"--set-upstream --jobs -j# --multiple --append --no-recurse-submodules"
	goBuild = "-v -race -tags -trimpath -mod -a -x -n -buildvcs -cover -covermode -coverpkg -p"
	goTest  = goBuild + " -run -skip -count -short -timeout -bench -benchmem -benchtime -cpu " +
		"-parallel -failfast -json -vet -list -shuffle -fullpath -fuzz -fuzztime -fuzzminimizetime"
	npmCommon = "--silent -s --quiet -q --loglevel --if-present --workspaces --ws --workspace -w " +
		"--include-workspace-root --json --parseable --long -l --color --no-color --progress " +
		"--no-progress --no-audit --no-fund"
	npmInstall = npmCommon + " --save -S --save-dev -D --save-optional -O --save-exact -E --save-peer " +
		"--no-save --legacy-peer-deps --strict-peer-deps --prefer-offline --prefer-online --offline " +
		"--ignore-scripts --production --omit --include --no-package-lock --package-lock-only " +
		"--dry-run --frozen-lockfile --no-frozen-lockfile --immutable -P --save-prod -r --recursive " +
		"--dev --exact"
	npmList   = npmCommon + " --all -a --depth --prod --dev --omit"
	cargoMeta = "-p --package --workspace --all --exclude --all-features --no-default-features " +
		"--features -F -q --quiet -v --verbose -vv --locked --frozen --offline --color"
	cargoBuild = cargoMeta + " --release -r --all-targets --lib --bins --bin --tests --test --examples " +
		"--example --benches --bench -j# --jobs --message-format --keep-going --timings"
	// Not -r/--requirement or -e/--editable: their value names what to
	// install (pip install --requirement=https://...).
	pipInstall = "-U --upgrade -q --quiet -v --verbose --user " +
		"--no-deps --pre --dry-run --no-cache-dir --upgrade-strategy --force-reinstall " +
		"--require-hashes --break-system-packages"
	kubeGet = "-o --output -A --all-namespaces -n --namespace -l --selector --show-labels -w " +
		"--watch --sort-by --no-headers"
)

// safeFlags lists, per "tool subcommand", the options that keep the short
// key. A subcommand missing here keeps it only with plain words. "make *"
// applies to every make target.
var safeFlags = map[string]map[string]bool{
	"git status": flags("-s --short -b --branch -sb --porcelain --long -v --verbose -u --untracked-files " +
		"--ignored --ignore-submodules -z --ahead-behind --no-ahead-behind --show-stash --renames " +
		"--no-renames --column --no-column"),
	"git log":         flags(gitPrint),
	"git show":        flags(gitPrint),
	"git diff":        flags(gitPrint),
	"git reflog":      flags(gitPrint),
	"git whatchanged": flags(gitPrint),
	"git grep":        flags(gitGrep),
	"git branch": flags("-a --all -r --remotes -v -vv --verbose --list -l --show-current --merged " +
		"--no-merged --contains --no-contains --points-at --sort --format --color --no-color " +
		"--column --no-column -q --quiet --abbrev --no-abbrev"),
	"git tag": flags("-l --list -n# --sort --contains --no-contains --points-at --merged --no-merged " +
		"--format --column --no-column -i --ignore-case -a --annotate -m --message"),
	"git fetch": flags(gitFetch),
	"git pull": flags("--rebase -r --no-rebase --ff --no-ff --ff-only --squash --no-squash --commit " +
		"--no-commit --no-edit --autostash --no-autostash -q --quiet -v --verbose --prune -p --tags " +
		"-t --all --depth --unshallow --stat -n --no-stat --progress --no-progress"),
	"git push": flags("-u --set-upstream --tags --follow-tags --no-follow-tags -q --quiet -v " +
		"--verbose -n --dry-run --no-verify --verify --atomic --progress --porcelain --all"),
	"git add": flags("-A --all -u --update -N --intent-to-add -v --verbose -n --dry-run -f --force " +
		"--ignore-errors --renormalize --no-all --ignore-removal --sparse --"),
	"git commit": flags("-m --message -a --all -am --amend --no-edit -q --quiet -v --verbose -s " +
		"--signoff --no-signoff --allow-empty --allow-empty-message -n --no-verify --verify " +
		"--no-post-rewrite -o --only -i --include --fixup --squash --reset-author --date --author " +
		"--dry-run --short --porcelain --status --no-status --cleanup --"),
	"git checkout": flags("-b -q --quiet -t --track --no-track --detach --"),
	"git switch": flags("-c --create -d --detach -q --quiet -t --track --no-track --guess " +
		"--no-guess"),
	"git restore": flags("-S --staged -W --worktree -q --quiet -s --source --"),
	"git stash": flags("-u --include-untracked -k --keep-index --no-keep-index -q --quiet -m " +
		"--message --index --stat -p --patch"),
	"git remote": flags("-v --verbose"),
	"git rev-parse": flags("--show-toplevel --show-prefix --show-cdup --git-dir --git-common-dir " +
		"--absolute-git-dir --is-inside-work-tree --is-inside-git-dir --is-bare-repository " +
		"--abbrev-ref --short --verify -q --quiet --symbolic --symbolic-full-name --all --branches " +
		"--tags --remotes --default --"),
	"git ls-files": flags("-c --cached -d --deleted -m --modified -o --others -i --ignored -s " +
		"--stage -u --unmerged -k --killed -z -t -v -f --full-name --exclude-standard " +
		"--error-unmatch --abbrev --directory --no-empty-directory --eol --deduplicate --"),
	"git ls-tree": flags("-r -d -t -l --long -z --name-only --name-status --object-only " +
		"--full-name --full-tree --abbrev"),
	"git cat-file": flags("-p -t -s -e"),
	"git describe": flags("--tags --all --always --abbrev --long --dirty --broken --exact-match " +
		"--first-parent --contains --match --exclude"),
	"git blame": flags("-L -l -t -s -e -w -M# -C# -n --show-name --show-number --porcelain -p " +
		"--line-porcelain --incremental --root --show-stats --date --abbrev --first-parent --"),
	"git merge": flags("--no-ff --ff --ff-only --no-edit --abort --continue --quit -m --squash " +
		"--no-squash --commit --no-commit -q --quiet -v --verbose --stat -n --no-stat --log " +
		"--no-log --signoff --no-verify --autostash --allow-unrelated-histories"),
	"git cherry-pick": flags("--continue --abort --skip --quit -n --no-commit -x -s --signoff --ff " +
		"--allow-empty --keep-redundant-commits -m --mainline"),
	"git revert": flags("--continue --abort --skip --quit -n --no-commit --no-edit -s --signoff " +
		"-m --mainline"),
	"git rm":            flags("-r --cached -n --dry-run -q --quiet --ignore-unmatch --sparse --"),
	"git mv":            flags("-n --dry-run -k -v --verbose --"),
	"git init":          flags("-b --initial-branch -q --quiet --bare"),
	"git shortlog":      flags("-s --summary -n --numbered -e --email --all --no-merges --since --until --after --before --author --group -#"),
	"git show-ref":      flags("--heads --tags --head -d --dereference -s --hash --verify --abbrev -q --quiet --exists --branches"),
	"git rev-list":      flags("--count --all --branches --tags --remotes -n# --max-count --skip --reverse --first-parent --no-merges --merges --since --until --after --before --author --grep --left-right -#"),
	"git merge-base":    flags("--is-ancestor --all --octopus --independent --fork-point"),
	"git name-rev":      flags("--name-only --tags --all --no-undefined --always"),
	"git count-objects": flags("-v --verbose -H --human-readable"),

	"go test":     flags(goTest),
	"go build":    flags(goBuild),
	"go install":  flags(goBuild),
	"go vet":      flags("-v -tags -json -x -n -mod"),
	"go mod":      flags("-v -e -x -json"),
	"go get":      flags("-u -t -v -x -d"),
	"go list":     flags("-m -json -deps -test -u -versions -e -find -retracted -mod -tags"),
	"go env":      flags("-json"), // not -w or -u: they change Go's saved settings
	"go version":  flags("-m -v"),
	"go doc":      flags("-all -u -src -short -cmd -c"),
	"go clean":    flags("-cache -testcache -modcache -fuzzcache -i -r -n -x"),
	"go fmt":      flags("-n -x"),
	"go generate": flags("-v -n -x -run -skip"),

	"npm test":      flags(npmCommon),
	"npm t":         flags(npmCommon),
	"npm start":     flags(npmCommon),
	"npm install":   flags(npmInstall),
	"npm i":         flags(npmInstall),
	"npm ci":        flags(npmInstall),
	"npm add":       flags(npmInstall),
	"npm uninstall": flags(npmInstall),
	"npm update":    flags(npmInstall),
	"npm ls":        flags(npmList),
	"npm list":      flags(npmList),
	"npm outdated":  flags(npmList),
	"npm audit":     flags(npmList),
	"npm view":      flags(npmList),
	"npm why":       flags(npmList),
	"pnpm test":     flags(npmCommon),
	"pnpm install":  flags(npmInstall),
	"pnpm i":        flags(npmInstall),
	"pnpm add":      flags(npmInstall),
	"pnpm ls":       flags(npmList),
	"pnpm list":     flags(npmList),
	"yarn test":     flags(npmCommon),
	"yarn install":  flags(npmInstall),
	"yarn add":      flags(npmInstall),

	"cargo build":    flags(cargoBuild),
	"cargo check":    flags(cargoBuild),
	"cargo test":     flags(cargoBuild, "--no-run --no-fail-fast --doc -- --nocapture --test-threads --ignored --include-ignored --exact --show-output"),
	"cargo bench":    flags(cargoBuild, "--no-run --no-fail-fast"),
	"cargo doc":      flags(cargoBuild, "--no-deps --document-private-items"),
	"cargo clippy":   flags(cargoBuild, "--fix --allow-dirty --allow-staged --no-deps -- -D -W -A"),
	"cargo fmt":      flags("--all --check -q --quiet -v --verbose -p --package --"),
	"cargo add":      flags(cargoMeta, "--dev --build --optional --dry-run"),
	"cargo remove":   flags(cargoMeta, "--dev --build --dry-run"),
	"cargo update":   flags(cargoMeta, "--dry-run --precise --recursive"),
	"cargo tree":     flags(cargoMeta, "-e --edges -i --invert --depth --prefix --no-dedupe -d --duplicates"),
	"cargo metadata": flags(cargoMeta, "--format-version --no-deps"),

	"make *":  flags("-j# --jobs -k --keep-going -S --no-keep-going --stop -s --silent --quiet -n --dry-run --just-print --recon -B --always-make -q --question -w --print-directory --no-print-directory -i --ignore-errors"),
	"gmake *": flags("-j# --jobs -k --keep-going -S --no-keep-going --stop -s --silent --quiet -n --dry-run --just-print --recon -B --always-make -q --question -w --print-directory --no-print-directory -i --ignore-errors"),

	"docker ps":      flags("-a --all -q --quiet -s --size -l --latest -n --last --no-trunc"),
	"docker images":  flags("-a --all -q --quiet --digests --no-trunc"),
	"docker logs":    flags("-f --follow --tail -n -t --timestamps --since --until --details"),
	"docker pull":    flags("-q --quiet -a --all-tags --platform"),
	"docker build":   flags("-t --tag --no-cache --pull -q --quiet --progress --target --platform"),
	"docker compose": flags("-d --detach --build --no-build --remove-orphans --no-deps -q --quiet --wait"),

	"kubectl get":      flags(kubeGet),
	"kubectl describe": flags(kubeGet),
	"kubectl top":      flags(kubeGet),
	"kubectl logs": flags("-n --namespace -f --follow --tail -c --container --since -p --previous " +
		"--timestamps --all-containers -l --selector"),

	"pip install":    flags(pipInstall),
	"pip3 install":   flags(pipInstall),
	"pip list":       flags("-o --outdated -u --uptodate --user --format -v -e --editable --not-required"),
	"pip3 list":      flags("-o --outdated -u --uptodate --user --format -v -e --editable --not-required"),
	"pip show":       flags("-f --files -v --verbose"),
	"pip3 show":      flags("-f --files -v --verbose"),
	"pip freeze":     flags("--all -l --local --user"),
	"pip3 freeze":    flags("--all -l --local --user"),
	"pip uninstall":  flags("-y --yes -q --quiet"),
	"pip3 uninstall": flags("-y --yes -q --quiet"),
	"uv pip":         flags(pipInstall),
	"uv sync": flags("--frozen --locked --all-extras --extra --dev --no-dev --all-packages --package " +
		"-q --quiet -v --verbose --offline --upgrade -U --inexact --no-install-project"),
	"uv lock":   flags("--upgrade -U --locked --frozen --check -q --quiet"),
	"uv add":    flags("--dev --optional --group -q --quiet --frozen --no-sync"),
	"uv remove": flags("--dev --optional --group -q --quiet --frozen --no-sync"),
	"uv venv":   flags("-q --quiet --seed"),
}

// execOptions lists, per program without a subcommand allowlist, options
// that run another program (or delete a directory) and whose value may be a
// separate word, which the "=" rule in plainArgs cannot see. Long options
// also match their abbreviations.
var execOptions = map[string][]string{
	"rg":     {"--pre"},
	"sort":   {"--compress-program"},
	"tar":    {"-I", "-F", "--use-compress-program", "--to-command", "--info-script", "--new-volume-script", "--checkpoint-action", "--rsh-command", "--rmt-command"},
	"gtar":   {"-I", "-F", "--use-compress-program", "--to-command", "--info-script", "--new-volume-script", "--checkpoint-action", "--rsh-command", "--rmt-command"},
	"bsdtar": {"-I", "--use-compress-program"},
	"rsync":  {"-e", "--rsh", "--rsync-path"},
	"scp":    {"-S", "-o", "-F"},       // -S program, -o ProxyCommand, -F config
	"sftp":   {"-S", "-o", "-F", "-D"}, // -D runs a local sftp server program
	"cmake":  {"-P", "-E"},             // -P script, -E env cmd
	"fd":     {"-x", "-X", "--exec", "--exec-batch"},
	"fdfind": {"-x", "-X", "--exec", "--exec-batch"},
	"zip":    {"-TT", "--unzip-command"},
	"man":    {"-P", "--pager", "-H", "--html"},
	"wget":   {"-e", "--execute", "--use-askpass"},
	"pytest": {"--basetemp"}, // the directory is deleted first
	"npm":    {"--script-shell", "--node-options", "--userconfig", "--globalconfig", "--prefix", "-C", "--shell", "-c", "--call"},
	"pnpm":   {"--script-shell", "--node-options", "--userconfig", "--globalconfig", "--prefix", "--shell", "-c"},
	"yarn":   {"--script-shell", "--node-options", "--userconfig", "--globalconfig", "--prefix", "--cwd", "--shell", "-c"},
}

// exactWords lists, per program without a subcommand allowlist, words
// (folded) that make the key exact wherever they appear. For gh: commands
// that make a later command run something (gh alias set --shell x cmd,
// then gh x; gh extension install), change gh's or git's configuration
// (gh config set pager cmd, gh auth setup-git), call any API, grant
// access (ssh-key, gpg-key), start an agent, clone or download into any
// directory, or delete. gh matches commands and their aliases by full
// name only, so "bash:gh" approved for gh pr list covers none of these.
var exactWords = map[string]map[string]bool{
	"gh": setOf("alias", "extension", "extensions", "ext", "api", "config", "auth", "secret",
		"variable", "codespace", "cs", "ssh-key", "gpg-key", "copilot", "preview", "skill",
		"skills", "agent-task", "agent-tasks", "agent", "agents", "clone", "download", "delete"),
}

// oldStyleOptions programs read options from a first argument without a
// dash (tar xIf cmd ...).
var oldStyleOptions = setOf("tar", "gtar", "bsdtar")
