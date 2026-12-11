package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/llm"
)

// doctorTimeout bounds each provider's endpoint check.
const doctorTimeout = 20 * time.Second

// cmdInit writes the default configuration file. It never overwrites one.
func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("thane init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "where to write the config file (default: $THANE_CONFIG or ~/.config/thane/config.json)")
	if err := fs.Parse(args); err != nil {
		return exitCodeForFlagError(err)
	}
	if fs.NArg() > 0 {
		errorf(stderr, "init takes no arguments")
		return exitError
	}
	p := *path
	if p == "" {
		p = config.DefaultPath()
	}
	if err := config.WriteDefault(p); err != nil {
		errorf(stderr, "%v", err)
		return exitError
	}
	fmt.Fprintf(stdout, "wrote %s (mode 0600)\n", p)
	fmt.Fprintln(stdout, `edit it to choose "default_provider", models and key sources ("api_key_env" or "api_key_cmd")`)
	return exitOK
}

// cmdDoctor reports, per provider, whether its key resolves and whether
// its endpoint answers a model listing. It never prints a key. This is the
// one command that contacts every configured endpoint; the user runs it on
// purpose.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("thane doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "config file (default: $THANE_CONFIG or ~/.config/thane/config.json)")
	only := fs.String("provider", "", "check only this provider")
	if err := fs.Parse(args); err != nil {
		return exitCodeForFlagError(err)
	}
	if fs.NArg() > 0 {
		errorf(stderr, "doctor takes no arguments")
		return exitError
	}
	p := *path
	if p == "" {
		p = config.DefaultPath()
	}

	fmt.Fprintf(stdout, "thane %s\n", version)
	cfg, warnings, err := config.Load(p)
	for _, w := range warnings {
		warnf(stdout, "%s", w)
	}
	if err != nil {
		errorf(stdout, "%v", err)
		return exitError
	}
	state := "found"
	if p == "" {
		state = "no home directory; using built-in defaults"
	} else if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		state = "not found; using built-in defaults; `thane init` creates it"
	}
	fmt.Fprintf(stdout, "config    %s (%s)\n", p, state)
	fmt.Fprintf(stdout, "data dir  %s\n", config.DataDir())
	if name, err := cfg.PickDefault(); err != nil {
		fmt.Fprintf(stdout, "default   none: %s\n", sanitize(err.Error()))
	} else {
		fmt.Fprintf(stdout, "default   %s\n", name)
	}
	fmt.Fprintln(stdout)

	names := cfg.ProviderNames()
	if *only != "" {
		if _, ok := cfg.Providers[*only]; !ok {
			errorf(stdout, "unknown provider %q (configured: %s)", *only, strings.Join(names, ", "))
			return exitError
		}
		names = []string{*only}
	}
	for _, name := range names {
		e := cfg.Providers[name]
		model := e.Model
		if model == "" {
			model = "adapter default"
		}
		fmt.Fprintf(stdout, "%s (type %s, model %s)\n", name, e.Type, sanitize(model))
		key, endpoint := checkProvider(cfg, name)
		fmt.Fprintf(stdout, "  key       %s\n  endpoint  %s\n", key, endpoint)
	}
	return exitOK
}

// checkProvider returns the KEY and ENDPOINT cells for one provider.
func checkProvider(cfg *config.Config, name string) (key, endpoint string) {
	e := cfg.Providers[name]
	pc, err := cfg.Resolve(name)
	if err != nil {
		return "problem: " + oneLine(err.Error()), "not checked"
	}
	switch {
	case e.Type == config.TypeClaudeCLI:
		key = "not used (Claude Code login)"
	case pc.APIKey != "":
		key = "found in " + keySource(e)
	default:
		key = "none (not required)"
	}

	p, err := newProvider(pc)
	if err != nil {
		return key, "problem: " + oneLine(llm.Redact(err.Error(), pc.APIKey))
	}
	if e.Type == config.TypeClaudeCLI {
		// Listing is static for claude-cli; finding the binary is the check.
		return key, "claude binary found (login is checked on first use)"
	}
	lister, ok := p.(llm.ModelLister)
	if !ok {
		return key, "cannot list models"
	}
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	models, err := lister.ListModels(ctx)
	if err != nil {
		return key, "problem: " + oneLine(llm.Redact(err.Error(), pc.APIKey))
	}
	return key, fmt.Sprintf("ok (%d models)", len(models))
}

// keySource names where a resolved key came from, never the key itself.
// It mirrors the order config.Resolve uses.
func keySource(e config.ProviderEntry) string {
	switch {
	case e.APIKeyEnv != "" && strings.TrimSpace(os.Getenv(e.APIKeyEnv)) != "":
		return "$" + e.APIKeyEnv
	case len(e.APIKeyCmd) > 0:
		return "api_key_cmd"
	case e.APIKey != "":
		return "config file (api_key)"
	case e.Type == config.TypeGemini:
		return "$GOOGLE_API_KEY"
	}
	return "?"
}

// oneLine sanitises s and keeps it on one line of bounded length.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(sanitize(s)), " ")
	const max = 160
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// exitCodeForFlagError: -h is not an error.
func exitCodeForFlagError(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	return exitError
}
