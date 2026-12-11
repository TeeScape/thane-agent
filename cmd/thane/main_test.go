package main

import (
	"errors"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/TeeScape/thane-agent/internal/config"
	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
)

func TestParseArgs(t *testing.T) {
	tests := []struct {
		args   []string
		prompt []string
		check  func(*options) bool
	}{
		{[]string{}, nil, func(o *options) bool { return !o.print }},
		{[]string{"-p", "fix the bug"}, []string{"fix the bug"}, func(o *options) bool { return o.print }},
		{[]string{"fix", "-mode", "yolo", "it"}, []string{"fix", "it"}, func(o *options) bool { return o.mode == "yolo" }},
		{[]string{"-add-dir", "a", "-add-dir", "b"}, nil, func(o *options) bool { return reflect.DeepEqual([]string(o.addDirs), []string{"a", "b"}) }},
		{[]string{"-p", "--", "-mode", "x"}, []string{"-mode", "x"}, func(o *options) bool { return o.mode == "" }},
		{[]string{"-provider", "ollama", "-model", "qwen2.5:3b", "hi"}, []string{"hi"}, func(o *options) bool {
			return o.provider == "ollama" && o.model == "qwen2.5:3b"
		}},
		{[]string{"-c", "-max-steps", "5"}, nil, func(o *options) bool { return o.cont && o.maxSteps == 5 }},
	}
	for _, tt := range tests {
		o, err := parseArgs(tt.args, io.Discard)
		if err != nil {
			t.Fatalf("parseArgs(%q): %v", tt.args, err)
		}
		if !reflect.DeepEqual(o.prompt, tt.prompt) {
			t.Errorf("parseArgs(%q) prompt = %q, want %q", tt.args, o.prompt, tt.prompt)
		}
		if !tt.check(o) {
			t.Errorf("parseArgs(%q) = %+v", tt.args, o)
		}
	}
	if _, err := parseArgs([]string{"-nope"}, io.Discard); err == nil {
		t.Error("unknown flag accepted")
	}
	if _, err := parseArgs([]string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: %v", err)
	}
}

func TestValidateOptions(t *testing.T) {
	bad := []options{
		{cont: true, resume: "x"},
		{maxSteps: -1},
		{mode: "careless"},
		{addDirs: stringList{" "}},
	}
	for _, o := range bad {
		if err := validateOptions(&o); err == nil {
			t.Errorf("validateOptions(%+v) accepted", o)
		}
	}
	if err := validateOptions(&options{mode: "auto-edit", maxSteps: 3}); err != nil {
		t.Error(err)
	}
}

func TestPromptFor(t *testing.T) {
	if p, err := promptFor([]string{"a", "b"}, strings.NewReader("ignored"), false); err != nil || p != "a b" {
		t.Errorf("args: %q %v", p, err)
	}
	if p, err := promptFor(nil, strings.NewReader("  from stdin\n"), false); err != nil || p != "from stdin" {
		t.Errorf("stdin: %q %v", p, err)
	}
	if _, err := promptFor(nil, strings.NewReader(""), true); err == nil {
		t.Error("terminal without prompt accepted")
	}
	if _, err := promptFor(nil, strings.NewReader(" \n"), false); err == nil {
		t.Error("empty stdin accepted")
	}
}

// Every provider type the config package accepts has an adapter.
func TestEveryConfigTypeHasConstructor(t *testing.T) {
	for name, e := range config.Default().Providers {
		if _, ok := constructors[e.Type]; !ok {
			t.Errorf("provider %s: no constructor for type %q", name, e.Type)
		}
	}
	for _, typ := range []string{config.TypeOpenAI, config.TypeAnthropic, config.TypeGemini, config.TypeOllama, config.TypeClaudeCLI} {
		if _, ok := constructors[typ]; !ok {
			t.Errorf("no constructor for %q", typ)
		}
	}
	if _, err := newProvider(llm.ProviderConfig{Name: "x", Type: "nope"}); err == nil {
		t.Error("unknown type accepted")
	}
}

// The factory builds each adapter offline and reports the right type.
func TestNewProviderTypes(t *testing.T) {
	for _, typ := range []string{config.TypeOpenAI, config.TypeAnthropic, config.TypeGemini, config.TypeOllama} {
		p, err := newProvider(llm.ProviderConfig{Name: "n-" + typ, Type: typ, APIKey: "test-key-1234", Model: "m1"})
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if p.Type() != typ || p.Name() != "n-"+typ || p.Model() != "m1" {
			t.Errorf("%s: got type %q name %q model %q", typ, p.Type(), p.Name(), p.Model())
		}
	}
}

func TestBuildProviderModelOverride(t *testing.T) {
	cfg := config.Default()
	p, window, err := buildProvider(cfg, "ollama", "qwen2.5:3b")
	if err != nil {
		t.Fatal(err)
	}
	if p.Model() != "qwen2.5:3b" || window != 16384 {
		t.Errorf("model %q window %d", p.Model(), window)
	}
	if _, _, err := buildProvider(cfg, "no-such", ""); err == nil {
		t.Error("unknown provider accepted")
	}
}

type scripted []string

func (s *scripted) ReadLine(string) (string, error) {
	if len(*s) == 0 {
		return "", io.EOF
	}
	l := (*s)[0]
	*s = (*s)[1:]
	return l, nil
}

func TestFirstLine(t *testing.T) {
	var out strings.Builder
	next := &scripted{"second"}
	r := &firstLine{line: "first", next: next, out: &out}
	var got []string
	for {
		l, err := r.ReadLine("> ")
		if err != nil {
			break
		}
		got = append(got, l)
	}
	if !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Errorf("got %q", got)
	}
	if out.String() != "> first\n" {
		t.Errorf("echo %q", out.String())
	}
	var _ core.LineReader = r
}

func TestSanitize(t *testing.T) {
	in := "ok\x1b[31mred\x07\r\n\tline‮evil\u0085"
	want := "ok?[31mred??\n\tline?evil?"
	if got := sanitize(in); got != want {
		t.Errorf("sanitize = %q, want %q", got, want)
	}
	if got := oneLine("a\n  b\x1b"); got != "a b?" {
		t.Errorf("oneLine = %q", got)
	}
}

func TestKeySourceNeverShowsKey(t *testing.T) {
	t.Setenv("THANE_TEST_KEY", "secret-value-123")
	e := config.ProviderEntry{Type: config.TypeOpenAI, APIKeyEnv: "THANE_TEST_KEY", APIKey: "literal-secret"}
	if got := keySource(e); got != "$THANE_TEST_KEY" {
		t.Errorf("keySource = %q", got)
	}
	e.APIKeyEnv = ""
	if got := keySource(e); got != "config file (api_key)" || strings.Contains(got, "literal-secret") {
		t.Errorf("keySource = %q", got)
	}
}
