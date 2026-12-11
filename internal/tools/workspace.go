package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
)

// Workspace confines file tools to a set of directories: the root (where
// thane was started) plus any extra directories the user allowed.
type Workspace struct {
	Root  string   // absolute, symlinks resolved
	Extra []string // absolute, symlinks resolved
}

// NewWorkspace resolves root and extra to real absolute directories.
func NewWorkspace(root string, extra ...string) (*Workspace, error) {
	r, err := realDir(root)
	if err != nil {
		return nil, err
	}
	w := &Workspace{Root: r}
	for _, e := range extra {
		d, err := realDir(e)
		if err != nil {
			return nil, err
		}
		w.Extra = append(w.Extra, d)
	}
	return w, nil
}

func realDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", p)
	}
	return real, nil
}

// ErrOutside is returned for paths that leave the workspace.
var ErrOutside = errors.New("path is outside the workspace")

// Resolve turns a model-supplied path (relative to Root, or absolute) into
// a real absolute path inside the workspace. Symlinks in the existing part
// of the path are resolved before the check, so a link pointing outside the
// workspace is refused. The final component may not exist yet (new files).
func (w *Workspace) Resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("empty path")
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("invalid path")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		return "", fmt.Errorf("%w: %s", ErrOutside, p)
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(w.Root, p)
	}
	real, err := resolveExisting(abs)
	if err != nil {
		return "", err
	}
	if !w.contains(real) {
		return "", fmt.Errorf("%w: %s", ErrOutside, p)
	}
	return real, nil
}

// resolveExisting evaluates symlinks of the longest existing prefix of abs
// and re-appends the missing tail.
func resolveExisting(abs string) (string, error) {
	cur := abs
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		// cur exists but cannot be resolved (dangling symlink, loop,
		// permission problem), or cannot even be stat'ed for a reason other
		// than not existing: refuse rather than guess where it points.
		if _, lerr := os.Lstat(cur); lerr == nil || !errors.Is(lerr, fs.ErrNotExist) {
			return "", fmt.Errorf("cannot resolve %s: %v", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot resolve %s", abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (w *Workspace) contains(real string) bool {
	if within(w.Root, real) {
		return true
	}
	for _, e := range w.Extra {
		if within(e, real) {
			return true
		}
	}
	return false
}

func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Rel shows abs relative to Root when it is inside it, else abs.
func (w *Workspace) Rel(abs string) string {
	if within(w.Root, abs) {
		if rel, err := filepath.Rel(w.Root, abs); err == nil {
			return rel
		}
	}
	return abs
}

// FoldName maps s to a canonical caseless form: every rune becomes the
// smallest member of its Unicode simple case-folding orbit, lower-cased.
// Case-insensitive file systems (default APFS on macOS) open "id_rſa"
// (U+017F) and "Id_RSA" as id_rsa, and strings.ToLower alone misses the
// first, so every secret-name comparison goes through FoldName.
//
// APFS uses full case folding, so a few runes also alias two or three ASCII
// letters there (".ßh" opens .ssh, ".conﬁg" opens .config). FoldName spells
// those out (multiFold), so IsSensitive and every other caller catch them.
func FoldName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		l := unicode.ToLower(min)
		if m, ok := multiFold[l]; ok {
			b.WriteString(m)
			continue
		}
		b.WriteRune(l)
	}
	return b.String()
}

// multiFold maps the runes that Unicode full case folding (default APFS)
// turns into several ASCII letters. Probed on macOS: besides U+017F and
// U+212A (handled by the simple fold above) these are the only runes that
// alias an ASCII name. U+1E9E (ẞ) folds to U+00DF first.
var multiFold = map[rune]string{
	'ß': "ss",
	'ﬀ': "ff", 'ﬁ': "fi", 'ﬂ': "fl", 'ﬃ': "ffi", 'ﬄ': "ffl",
	'ﬅ': "st", 'ﬆ': "st",
}

var (
	sensitiveMu   sync.RWMutex
	sensitiveDirs []string // folded, slash-separated, absolute, with trailing "/"
)

// AddSensitiveDir marks every path inside dir as sensitive (thane's own
// config and data directories, for example). dir should be absolute; both
// its given and its symlink-resolved form are registered. Only absolute
// paths passed to IsSensitive can match these directories.
func AddSensitiveDir(dir string) {
	if dir == "" || !filepath.IsAbs(dir) {
		return
	}
	forms := []string{filepath.Clean(dir)}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != forms[0] {
		forms = append(forms, real)
	}
	sensitiveMu.Lock()
	defer sensitiveMu.Unlock()
	for _, f := range forms {
		f = strings.TrimSuffix(FoldName(filepath.ToSlash(f)), "/") + "/"
		dup := false
		for _, have := range sensitiveDirs {
			if have == f {
				dup = true
				break
			}
		}
		if !dup {
			sensitiveDirs = append(sensitiveDirs, f)
		}
	}
}

// sensitiveDirNames are path segments whose whole subtree holds secrets.
var sensitiveDirNames = []string{
	"/.ssh/", "/.aws/", "/.gnupg/", "/.kube/", "/.docker/", "/.config/gcloud/",
	"/.azure/", "/.dsh/", "/.config/gh/", "/.config/thane/", "/.password-store/",
	"/library/keychains/",
}

// IsSensitive reports whether a path likely holds secrets. Reading such a
// file sends it to the model provider, so tools mark those calls
// Sensitive and search tools skip them unless targeted directly. The check
// is caseless (see FoldName). Callers that walk directories must check the
// absolute path too, not only a path relative to the walk base, or
// multi-segment patterns such as /.config/gcloud/ and the directories
// registered with AddSensitiveDir cannot match.
func IsSensitive(path string) bool {
	slash := FoldName(filepath.ToSlash(path))
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	slashDir := slash + "/"
	for _, dir := range sensitiveDirNames {
		if strings.Contains(slashDir, dir) {
			return true
		}
	}
	sensitiveMu.RLock()
	for _, dir := range sensitiveDirs {
		if strings.HasPrefix(slashDir, dir) {
			sensitiveMu.RUnlock()
			return true
		}
	}
	sensitiveMu.RUnlock()
	if strings.HasSuffix(slash, "/.git/config") {
		return true
	}
	base := slash[strings.LastIndex(slash, "/")+1:]
	if base == "config" || base == "config.worktree" {
		// Other git configs can hold credentials too (url.insteadOf, http
		// headers): .git/config.worktree, a submodule's .git/modules/<m>/config,
		// a linked worktree's config and a bare repository's <name>.git/config.
		parent := slash[:len(slash)-len(base)]
		if strings.HasSuffix(parent, ".git/") || strings.Contains(parent, "/.git/modules/") ||
			strings.Contains(parent, "/.git/worktrees/") {
			return true
		}
	}
	switch base {
	case ".env", ".envrc", ".netrc", ".npmrc", ".pypirc", ".git-credentials", ".pgpass",
		".vault-token", "credentials", "credentials.json", "credentials.yaml", "credentials.yml",
		"credentials.toml", ".credentials.json", ".credentials.yaml", "secrets.json",
		"secrets.yaml", "secrets.yml", "service-account.json", "id_rsa", "id_dsa", "id_ecdsa",
		"id_ed25519", "htpasswd", ".htpasswd",
		".bash_history", ".zsh_history", ".sh_history", ".history", ".python_history",
		".node_repl_history", ".psql_history", ".mysql_history", ".sqlite_history", ".lesshst",
		"fish_history":
		return true
	}
	if strings.HasPrefix(base, ".env.") {
		switch strings.TrimPrefix(base, ".env.") {
		case "example", "sample", "template", "dist", "defaults":
			return false
		}
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx",
		".ovpn", ".tfvars", ".tfstate", ".tfstate.backup"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	for _, pre := range []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"} {
		if strings.HasPrefix(base, pre) && !strings.HasSuffix(base, ".pub") {
			return true
		}
	}
	return false
}
