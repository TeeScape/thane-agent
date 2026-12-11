package fstools

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/tools"
)

// Names that case-insensitive file systems open as a secret (default APFS
// treats U+017F as "s" and U+212A as "k") are secrets too, whether the
// alias is in the path the model gave or in a symlink target.
func TestSensitiveFoldedAliases(t *testing.T) {
	e := newEnv(t)
	e.put("deploy/id_rsa", "-----BEGIN KEY----- TOPSECRET\n")
	e.put("config/service-account.json", `{"private_key":"TOPSECRET"}`+"\n")
	aliases := []string{
		"deploy/id_rſa", "deploy/ID_RſA", "config/ſervice-account.json",
		".ſsh/config", ".Kube/config", "credentialſ.json",
	}
	for _, p := range aliases {
		tg, err := e.st.resolve(p)
		if err != nil {
			t.Fatalf("resolve %q: %v", p, err)
		}
		if !tg.sensitive {
			t.Errorf("%q not sensitive", p)
		}
	}
	// Where the file system opens the alias as the real file (macOS), the
	// read and a grep of that one file must ask.
	for _, p := range aliases[:3] {
		pv, err := e.preview("read_file", args{"path": p})
		if err != nil {
			continue // case-sensitive file system: the alias is another, missing file
		}
		if !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
			t.Errorf("read_file %q: %+v", p, pv)
		}
		if pv := e.mustPreview("grep", args{"pattern": "TOPSECRET", "path": p}); !pv.Sensitive {
			t.Errorf("grep %q: %+v", p, pv)
		}
	}
	// The alias in a symlink target.
	e.symlink("deploy/id_rſa", "notes.txt")
	if tg, err := e.st.resolve("notes.txt"); err == nil && !tg.sensitive {
		t.Error("link to an aliased secret not sensitive")
	}
	// Writes too.
	if pv := e.mustPreview("write_file", args{"path": ".ſsh/authorized_keys", "content": "ssh-ed25519 AAAA\n"}); !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
		t.Errorf("write .ſsh/authorized_keys: %+v", pv)
	}
}

// The name a file is stored under counts, not only the spelling used to
// reach it: a hard link to a secret under an innocent name next to it is a
// secret too.
func TestStoredNameSensitive(t *testing.T) {
	e := newEnv(t)
	key := e.put("keys/id_ed25519", "TOPSECRET\n")
	e.put("keys/readme.txt", "how to rotate\n")
	if err := os.Link(key, filepath.Join(e.root, "keys", "notes.txt")); err != nil {
		t.Skipf("hard link: %v", err)
	}
	if pv := e.mustPreview("read_file", args{"path": "keys/notes.txt"}); !pv.Sensitive {
		t.Errorf("hard link to a key: %+v", pv)
	}
	if pv := e.mustPreview("read_file", args{"path": "keys/readme.txt"}); pv.Sensitive {
		t.Errorf("ordinary file next to a key: %+v", pv)
	}
	// The workspace root itself is never compared with its siblings.
	if pv := e.mustPreview("list_dir", args{}); pv.Sensitive {
		t.Errorf("root listing: %+v", pv)
	}
}

// Common secret holders beyond the classic names: direnv, Terraform, a git
// config with a token, shell history.
func TestSensitiveExtendedNames(t *testing.T) {
	e := newEnv(t)
	secrets := map[string]string{
		".envrc":                  "export AWS_SECRET_ACCESS_KEY=TOPSECRET-B\n",
		"infra/prod.tfvars":       "db_password = \"TOPSECRET-C\"\n",
		"infra/terraform.tfstate": "TOPSECRET-D\n",
		".git/config":             "[remote]\n\turl = https://u:TOPSECRET-E@example.com/r.git\n",
		".zsh_history":            "export TOKEN=TOPSECRET-F\n",
		".vault-token":            "TOPSECRET-G\n",
	}
	for p, c := range secrets {
		e.put(p, c)
	}
	e.put(".git/HEAD", "ref: refs/heads/TOPSECRET-main\n")
	e.put("app.go", "// TOPSECRET- marks test data\n")
	for p := range secrets {
		pv := e.mustPreview("read_file", args{"path": p})
		if !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
			t.Errorf("read_file %s: %+v", p, pv)
		}
	}
	got := e.ok("grep", args{"pattern": "TOPSECRET-"})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{"app.go:1: // TOPSECRET- marks test data"}) {
		t.Fatalf("grep = %q", l)
	}
	contains(t, got, "may hold secrets")
	// Walking .git itself: config straddles the base, HEAD is ordinary.
	got = e.ok("grep", args{"pattern": "TOPSECRET", "path": ".git"})
	notContains(t, got, "TOPSECRET-E")
	contains(t, got, ".git/HEAD:1:")
	contains(t, got, "1 entry that may hold secrets")
	notContains(t, e.ok("list_dir", args{"path": ".git"}), "config")
	notContains(t, e.ok("glob", args{"pattern": "*", "path": ".git"}), "config")
}

// Directories registered with tools.AddSensitiveDir (thane's own config and
// data) are secret wherever the file tools meet them.
func TestAddSensitiveDirAppliesToFileTools(t *testing.T) {
	e := newEnv(t)
	e.put("thanehome/config.json", `{"api_key":"sk-TOPSECRET"}`+"\n")
	e.put("thanehome/sessions/a.json", "TOPSECRET transcript\n")
	e.put("main.go", "package main // TOPSECRET? no\n")
	tools.AddSensitiveDir(filepath.Join(e.root, "thanehome"))

	for _, p := range []string{"thanehome/config.json", "thanehome", filepath.Join(e.root, "thanehome", "sessions", "a.json")} {
		if tg, err := e.st.resolve(p); err != nil || !tg.sensitive {
			t.Errorf("%s: sensitive=%v err=%v", p, tg.sensitive, err)
		}
	}
	got := e.ok("grep", args{"pattern": "TOPSECRET"})
	notContains(t, got, "sk-TOPSECRET")
	notContains(t, got, "transcript")
	contains(t, got, "main.go:1:")
	contains(t, got, "may hold secrets")
	notContains(t, e.ok("list_dir", args{}), "thanehome")
	notContains(t, e.ok("glob", args{"pattern": "**/*.json"}), "thanehome")

	// Naming it directly asks, and then shows its ordinary files: the
	// absolute check does not hide everything below an approved base.
	if pv := e.mustPreview("list_dir", args{"path": "thanehome"}); !pv.Sensitive {
		t.Errorf("list thanehome: %+v", pv)
	}
	contains(t, e.ok("list_dir", args{"path": "thanehome"}), "config.json")
	contains(t, e.ok("grep", args{"pattern": "transcript", "path": "thanehome"}), "thanehome/sessions/a.json:1:")
}

// A walk started inside a directory whose secret pattern spans two
// segments (.config/gcloud) still hides it, also when that directory is an
// extra workspace directory.
func TestWalkChecksAbsolutePaths(t *testing.T) {
	e := newEnv(t)
	e.put(".config/gcloud/application_default_credentials.json", `{"refresh_token":"TOPSECRET-G"}`+"\n")
	e.put(".config/app/settings.json", `{"refresh_token":"fine"}`+"\n")

	if pv := e.mustPreview("grep", args{"pattern": "refresh_token", "path": ".config"}); pv.Sensitive {
		t.Errorf("grep .config preview: %+v", pv)
	}
	got := e.ok("grep", args{"pattern": "refresh_token", "path": ".config"})
	notContains(t, got, "TOPSECRET-G")
	contains(t, got, ".config/app/settings.json:1:")
	contains(t, got, "may hold secrets")
	got = e.ok("glob", args{"pattern": "**/*.json", "path": ".config"})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{".config/app/settings.json"}) {
		t.Fatalf("glob = %q", l)
	}
	got = e.ok("list_dir", args{"path": ".config"})
	if l := outputLines(got); !reflect.DeepEqual(l, []string{"app/"}) {
		t.Fatalf("list_dir = %q", l)
	}

	// The same through an extra directory that is itself a .config.
	home := outsideDir(t)
	cfg := filepath.Join(home, ".config")
	for rel, c := range map[string]string{"gcloud/credentials.db": "TOPSECRET-X\n", "app/a.txt": "TOPSECRET-ok\n"} {
		p := filepath.Join(cfg, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := tools.NewWorkspace(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	g := New(ws)[5]
	r := g.Run(context.Background(), js(args{"pattern": "TOPSECRET", "path": cfg}))
	notContains(t, r.Output, "TOPSECRET-X")
	contains(t, r.Output, "TOPSECRET-ok")
}

// An approved sensitive base (.ssh) still shows its ordinary files and
// hides the keys in it.
func TestApprovedSensitiveBaseStillLists(t *testing.T) {
	e := newEnv(t)
	e.put(".ssh/config", "Host example\n")
	e.put(".ssh/id_rsa", "Host TOPSECRET-K\n")
	if pv := e.mustPreview("grep", args{"pattern": "Host", "path": ".ssh"}); !pv.Sensitive {
		t.Fatalf("grep .ssh preview: %+v", pv)
	}
	got := e.ok("grep", args{"pattern": "Host", "path": ".ssh"})
	contains(t, got, ".ssh/config:1: Host example")
	notContains(t, got, "TOPSECRET-K")
	if l := outputLines(e.ok("glob", args{"pattern": "*", "path": ".ssh"})); !reflect.DeepEqual(l, []string{".ssh/config"}) {
		t.Fatalf("glob .ssh = %q", l)
	}
}

// Reading .git/config is about secrets; writing anywhere under .git is
// dangerous (git may run it), and the write label says so.
func TestGitConfigLabels(t *testing.T) {
	e := newEnv(t)
	e.put(".git/config", "[core]\n")
	if pv := e.mustPreview("read_file", args{"path": ".git/config"}); !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
		t.Errorf("read .git/config: %+v", pv)
	}
	if pv := e.mustPreview("write_file", args{"path": ".git/info/exclude", "content": "x\n"}); !pv.Sensitive || !strings.HasPrefix(pv.Summary, "DANGEROUS: ") {
		t.Errorf("write .git/info/exclude: %+v", pv)
	}
}

// Default APFS folds some runes to several letters (Unicode full case
// folding): "ß" opens "ss", "ﬁ" (U+FB01) opens "fi", "ﬆ" (U+FB06) opens
// "st". tools.FoldName maps rune to rune and misses these, so before the
// file tools spelled them out, ".ßh/config", ".conﬁg/gh/hosts.yml" and a
// grep of ".conﬁg" read secrets without asking, and write_file
// ".ßh/authorized_keys2" was not flagged.
func TestSensitiveMultiRuneFolds(t *testing.T) {
	e := newEnv(t)
	e.put(".ssh/config", "Host TOPSECRET-SSHCFG\n")
	e.put(".config/gh/hosts.yml", "oauth_token: TOPSECRET-GH\n")
	e.put(".config/gcloud/adc.json", `{"refresh_token":"TOPSECRET-GC"}`+"\n")
	e.put(".config/app/settings.json", `{"theme":"TOPSECRET-ok"}`+"\n")
	tools.AddSensitiveDir(filepath.Join(e.root, "thanestate"))
	for _, p := range []string{
		".ßh/config", ".ẞH/authorized_keys", ".ßh",
		".conﬁg/gh/hosts.yml", ".conﬁg/gcloud/adc.json", ".conﬁg/thane/config.json",
		".git/conﬁg", "infra/terraform.tfﬆate", "infra/prod.tfﬆate.backup",
		"app.keyﬅore", ".bash_hiﬆory", ".paßword-store/a.gpg", ".htpaßwd",
		"thaneﬆate/history",
	} {
		tg, err := e.st.resolve(p)
		if err != nil {
			t.Fatalf("resolve %q: %v", p, err)
		}
		if !tg.sensitive {
			t.Errorf("%q not sensitive", p)
		}
	}
	for _, p := range []string{"Straße/main.go", "ﬁle.txt", "eﬀect.go", "ﬆyle.css"} {
		if tg, err := e.st.resolve(p); err != nil || tg.sensitive {
			t.Errorf("%q: sensitive=%v err=%v", p, tg.sensitive, err)
		}
	}
	if pv := e.mustPreview("write_file", args{"path": ".ßh/authorized_keys2", "content": "ssh-ed25519 AAAA\n"}); !pv.Sensitive || !strings.HasPrefix(pv.Summary, "SECRETS: ") {
		t.Errorf("write .ßh/authorized_keys2: %+v", pv)
	}
	// Where the file system opens the alias (macOS), walks started at it
	// hide the secrets too.
	if _, err := os.Lstat(filepath.Join(e.root, ".conﬁg")); err != nil {
		return // case-sensitive file system: the alias is another, missing name
	}
	got := e.ok("grep", args{"pattern": "TOPSECRET", "path": ".conﬁg"})
	notContains(t, got, "TOPSECRET-GH")
	notContains(t, got, "TOPSECRET-GC")
	contains(t, got, "TOPSECRET-ok")
	if l := outputLines(e.ok("list_dir", args{"path": ".conﬁg"})); !reflect.DeepEqual(l, []string{"app/"}) {
		t.Errorf("list_dir .conﬁg = %q", l)
	}
	if pv := e.mustPreview("read_file", args{"path": ".ßh/config"}); !pv.Sensitive {
		t.Errorf("read .ßh/config: %+v", pv)
	}
}
