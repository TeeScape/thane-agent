package tools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFoldName(t *testing.T) {
	cases := map[string]string{
		"id_rſa":      "id_rsa",
		"ID_RSA":      "id_rsa",
		"Key":         "key",
		".SSH/Config": ".ssh/config",
		// Full case folding (default APFS): one rune, several letters.
		".ßh/id_rsa":      ".ssh/id_rsa",
		".ẞH":             ".ssh",
		".conﬁg/gh":       ".config/gh",
		"x.tfﬆate":        "x.tfstate",
		"ﬀ ﬂ ﬃ ﬄ ﬅ":       "ff fl ffi ffl st",
		"/u/.local/ſhare": "/u/.local/share",
	}
	for in, want := range cases {
		if got := FoldName(in); got != want {
			t.Errorf("FoldName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsSensitive(t *testing.T) {
	yes := []string{
		"id_rſa", "config/ſervice-account.json", ".SSH/config", ".ssh/config", "/home/u/.ssh/known_hosts",
		".env", ".env.local", ".envrc", "prod.tfvars", "terraform.tfstate", "terraform.tfstate.backup",
		".vault-token", "/u/.cargo/credentials.toml", "/u/.config/gh/hosts.yml", "repo/.git/config",
		"/u/.config/gcloud/application_default_credentials.json", "/u/.zsh_history", "server.KEY",
		"/u/.config/thane/config.json", "/Users/u/Library/Keychains/login.keychain-db", "id_ed25519_work",
		// Multi-letter folds (see FoldName).
		"deploy/.pgpaß", ".ßh/config", "/u/.conﬁg/gh/hosts.yml", ".git/conﬁg", "x.tfﬆate",
		// Other git configs and the fish shell history.
		"repo/.git/config.worktree", "repo/.git/modules/sub/config", "/srv/repo.git/config",
		".git/worktrees/w/config.worktree", "/u/.local/share/fish/fish_history",
	}
	no := []string{
		".env.example", "id_rsa.pub", "main.go", "README.md", ".git/HEAD", "docs/keys.md", "monkey.go",
		"gitconfig", "src/config", "/x/digit/config", ".git/modules/sub/HEAD", "config.worktree",
	}
	for _, p := range yes {
		if !IsSensitive(p) {
			t.Errorf("IsSensitive(%q) = false, want true", p)
		}
	}
	for _, p := range no {
		if IsSensitive(p) {
			t.Errorf("IsSensitive(%q) = true, want false", p)
		}
	}
}

func TestAddSensitiveDir(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "Data")
	if IsSensitive(filepath.Join(data, "sessions", "x.json")) {
		t.Fatal("not registered yet")
	}
	AddSensitiveDir(data)
	if !IsSensitive(filepath.Join(data, "sessions", "x.json")) || !IsSensitive(filepath.Join(dir, "data", "y")) {
		t.Fatal("registered dir not sensitive (caseless)")
	}
	if IsSensitive(filepath.Join(dir, "Database", "y")) {
		t.Fatal("prefix without separator must not match")
	}
}

func TestResolve(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws.Root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "nope"), filepath.Join(ws.Root, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../x", "/etc/passwd", "~/x", "link/f", "link", "a/../../x"} {
		if _, err := ws.Resolve(p); !errors.Is(err, ErrOutside) {
			t.Errorf("Resolve(%q) = %v, want ErrOutside", p, err)
		}
	}
	for _, p := range []string{"", "a\x00b", "dangling", "dangling/x"} {
		if _, err := ws.Resolve(p); err == nil {
			t.Errorf("Resolve(%q) should fail", p)
		}
	}
	got, err := ws.Resolve("new/dir/file.txt")
	if err != nil || got != filepath.Join(ws.Root, "new", "dir", "file.txt") {
		t.Fatalf("Resolve new file = %q, %v", got, err)
	}
}
