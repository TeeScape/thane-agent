package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Template is the jobs file `thane jobs init` writes: one disabled example
// of each kind, to edit and enable.
const Template = `{
  "report_dir": "~/thane-reports",
  "keep_days": 30,
  "provider": "ollama",
  "model": "qwen2.5:3b",
  "language": "Thai",
  "private_hosts": [],
  "jobs": [
    {
      "name": "system-log",
      "kind": "summarize",
      "command": "journalctl --since yesterday --priority warning --no-pager",
      "prompt": "Group repeated messages and say which service each comes from.",
      "disabled": true
    },
    {
      "name": "git-today",
      "kind": "summarize",
      "dir": "~/code/myproject",
      "command": "git log --since=yesterday --stat --no-color",
      "disabled": true
    },
    {
      "name": "triage-changes",
      "kind": "triage",
      "dir": "~/code/myproject",
      "command": "git log --since=yesterday -p --no-color",
      "escalate_provider": "gemini",
      "disabled": true
    },
    {
      "name": "review-go",
      "kind": "review",
      "dir": "~/code/myproject",
      "files": ["**/*.go"],
      "max_files": 5,
      "revisit_days": 30,
      "disabled": true
    },
    {
      "name": "draft-docs",
      "kind": "draft",
      "dir": "~/code/myproject",
      "files": ["cmd/**/*.go"],
      "max_files": 3,
      "disabled": true
    },
    {
      "name": "private-notes",
      "kind": "private",
      "dir": "~/private/notes",
      "files": ["*.txt", "*.md"],
      "per_file": false,
      "prompt": "List every date, appointment and money amount with the file it is in.",
      "disabled": true
    }
  ]
}
`

// WriteTemplate writes Template to path; it never overwrites a file.
func WriteTemplate(path string) error {
	if path == "" {
		return errors.New("no path for the jobs file")
	}
	if _, err := Parse([]byte(Template), "template"); err != nil {
		return fmt.Errorf("built-in template: %v", err) // a bug
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists; edit it, or remove it first", path)
		}
		return err
	}
	if _, err := f.WriteString(Template); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
