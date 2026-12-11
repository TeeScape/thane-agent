package ui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/TeeScape/thane-agent/internal/core"
	"github.com/TeeScape/thane-agent/internal/llm"
)

// helpText lists the slash commands for /help.
var helpText = [][2]string{
	{"/help", "show this help"},
	{"/provider [name]", "show the providers, or switch to one"},
	{"/model [name]", "list the provider's models, or switch to one"},
	{"/mode [mode]", "show or set the permission mode"},
	{"/clear", "start a new conversation"},
	{"/compact", "replace the conversation with a summary to free context"},
	{"/usage", "token usage of this session"},
	{"/sessions", "list the saved sessions of this workspace"},
	{"/resume <id>", "continue a saved session (a unique id prefix is enough)"},
	{"/tools", "list the tools the model can use"},
	{"/exit", "quit (also Ctrl-D)"},
}

// modeHelp explains each permission mode for /mode.
var modeHelp = map[core.Mode]string{
	core.ModeReadOnly: "reads run; writes and commands are refused",
	core.ModeAsk:      "reads run; writes and commands ask first (default)",
	core.ModeAutoEdit: "reads and writes run; commands ask first",
	core.ModeYolo:     "everything runs without asking (sensitive actions still ask)",
}

// maxSessionsShown bounds the /sessions listing.
const maxSessionsShown = 30

// listModelsTimeout bounds /model's request for the model list.
const listModelsTimeout = 30 * time.Second

// command runs a slash command line and reports whether to quit.
func (r *repl) command(ctx context.Context, line string) (quit bool) {
	fields := strings.Fields(line)
	name, args := fields[0], fields[1:]
	switch name {
	case "/help":
		r.cmdHelp()
	case "/provider":
		r.cmdProvider(args)
	case "/model":
		r.cmdModel(ctx, args)
	case "/mode":
		r.cmdMode(args)
	case "/clear":
		r.cmdClear()
	case "/compact":
		r.cmdCompact(ctx)
	case "/usage":
		r.cmdUsage()
	case "/sessions":
		r.cmdSessions()
	case "/resume":
		r.cmdResume(args)
	case "/tools":
		r.cmdTools()
	case "/exit", "/quit":
		return true
	default:
		r.fail("unknown command " + name + " (try /help)")
	}
	return false
}

// tooMany reports (and complains) when a command got more than limit arguments.
func (r *repl) tooMany(args []string, limit int, usage string) bool {
	if len(args) > limit {
		r.fail("usage: " + usage)
		return true
	}
	return false
}

func (r *repl) cmdHelp() {
	for _, h := range helpText {
		r.say(fmt.Sprintf("  %-18s %s", h[0], r.st.dim(h[1])))
	}
	r.say(r.st.dim("Ctrl-C cancels a running request and clears the line at the prompt."))
	r.say(r.st.dim("To send a message that starts with \"/\", start it with a space."))
}

func (r *repl) cmdProvider(args []string) {
	if r.tooMany(args, 1, "/provider [name]") {
		return
	}
	if len(args) == 0 {
		cur := r.eng.Provider()
		r.say("provider: " + providerLabel(cur))
		for _, n := range r.o.ProviderNames {
			mark := "  "
			if cur != nil && cur.Name() == n {
				mark = "* "
			}
			r.say("  " + mark + clean(n))
		}
		return
	}
	if r.o.SwitchProvider == nil {
		r.fail("switching providers is not available")
		return
	}
	p, window, err := r.o.SwitchProvider(args[0])
	if err != nil {
		r.fail(err.Error())
		return
	}
	if p == nil {
		r.fail("no provider named " + args[0])
		return
	}
	r.eng.SetProvider(p, window)
	r.say("provider: " + providerLabel(p))
}

func (r *repl) cmdModel(ctx context.Context, args []string) {
	if r.tooMany(args, 1, "/model [name]") {
		return
	}
	p := r.eng.Provider()
	if p == nil {
		r.fail("no provider")
		return
	}
	if len(args) == 1 {
		p.SetModel(args[0])
		r.say("model: " + providerLabel(p))
		return
	}
	r.say("model: " + providerLabel(p))
	lister, ok := p.(llm.ModelLister)
	if !ok {
		r.say(r.st.dim("this provider cannot list its models; set one with /model <name>"))
		return
	}
	var models []string
	err := r.intr.run(ctx, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, listModelsTimeout)
		defer cancel()
		var err error
		models, err = lister.ListModels(ctx)
		return err
	})
	if err != nil {
		r.report(ctx, fmt.Errorf("listing models: %w", err))
		return
	}
	sort.Strings(models)
	for _, m := range models {
		mark := "  "
		if m == p.Model() {
			mark = "* "
		}
		r.say("  " + mark + clean(m))
	}
}

func (r *repl) cmdMode(args []string) {
	if r.tooMany(args, 1, "/mode [readonly|ask|auto-edit|yolo]") {
		return
	}
	if len(args) == 0 {
		cur := r.eng.Mode()
		r.say("mode: " + clean(string(cur)))
		for _, m := range core.Modes {
			mark := "  "
			if m == cur {
				mark = "* "
			}
			r.say(fmt.Sprintf("  %s%-10s %s", mark, m, r.st.dim(modeHelp[m])))
		}
		return
	}
	m, err := core.ParseMode(args[0])
	if err != nil {
		r.fail(err.Error())
		return
	}
	r.eng.SetMode(m)
	r.say("mode: " + string(m))
	if m == core.ModeYolo {
		r.say(r.st.yellow("tools now run without asking; sensitive actions still ask"))
	}
}

func (r *repl) cmdClear() {
	r.eng.Reset()
	if r.o.Sessions != nil {
		r.o.Sessions.New()
	}
	r.say(r.st.dim("started a new conversation"))
}

func (r *repl) cmdCompact(ctx context.Context) {
	if len(r.eng.History()) == 0 {
		r.say(r.st.dim("nothing to compact"))
		return
	}
	err := r.intr.run(ctx, func(ctx context.Context) error {
		return r.eng.Compact(ctx, r.pr)
	})
	r.pr.finish()
	if err != nil {
		r.report(ctx, err)
		return
	}
	r.say(r.st.dim("conversation compacted"))
}

func (r *repl) cmdUsage() {
	s := r.eng.Stats()
	u := s.Usage
	r.say(fmt.Sprintf("requests  %d", s.Requests))
	in := fmt.Sprintf("input     %d tokens", u.InputTokens)
	if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
		in += fmt.Sprintf(" (cache read %d, cache write %d)", u.CacheReadTokens, u.CacheWriteTokens)
	}
	r.say(in)
	r.say(fmt.Sprintf("output    %d tokens", u.OutputTokens))
	if s.ContextWindow > 0 {
		r.say(fmt.Sprintf("context   %d of %d tokens (%d%%)",
			s.LastInputTokens, s.ContextWindow, s.LastInputTokens*100/s.ContextWindow))
	} else {
		r.say(fmt.Sprintf("context   %d tokens (window unknown)", s.LastInputTokens))
	}
}

func (r *repl) cmdSessions() {
	if r.o.Sessions == nil {
		r.say(r.st.dim("sessions are not being saved"))
		return
	}
	list, err := r.o.Sessions.List()
	if err != nil {
		r.fail("listing sessions: " + err.Error())
		return
	}
	if len(list) == 0 {
		r.say(r.st.dim("no saved sessions for this workspace"))
		return
	}
	cur := r.o.Sessions.CurrentID()
	for i, s := range list {
		if i == maxSessionsShown {
			r.say(r.st.dim(fmt.Sprintf("  … %d older sessions", len(list)-i)))
			break
		}
		mark := "  "
		if s.ID == cur {
			mark = "* "
		}
		r.say(fmt.Sprintf("%s%s  %s  %s  %d msgs  %s", mark, clean(s.ID),
			s.Updated.Local().Format("2006-01-02 15:04"),
			clean(s.Provider+"/"+s.Model), s.Messages,
			clip(oneLine(clean(s.Title)), 60)))
	}
}

func (r *repl) cmdResume(args []string) {
	if r.o.Sessions == nil {
		r.fail("sessions are not being saved")
		return
	}
	if len(args) != 1 {
		r.fail("usage: /resume <id>")
		return
	}
	h, err := r.o.Sessions.Resume(args[0])
	if err != nil {
		r.fail(err.Error())
		return
	}
	r.eng.LoadHistory(h)
	r.say(fmt.Sprintf("resumed %s (%d messages)", clean(r.o.Sessions.CurrentID()), len(h)))
	// A session another live thane process holds is continued under a new id
	// (internal/session's lock), so neither overwrites the other: say so.
	if f, ok := r.o.Sessions.(sessionForker); ok {
		if from, pid, forked := f.ForkedFrom(); forked {
			owner := "another thane process"
			if pid > 0 {
				owner = fmt.Sprintf("another thane process (pid %d)", pid)
			}
			r.say(r.st.dim(fmt.Sprintf("session %s is in use by %s; continuing in a new session %s",
				clean(from), owner, clean(r.o.Sessions.CurrentID()))))
		}
	}
}

// sessionForker is implemented by session stores that fork a session held
// by another process (internal/session.Recorder). It is optional, so
// core.Sessions is unchanged.
type sessionForker interface {
	ForkedFrom() (id string, pid int, ok bool)
}

func (r *repl) cmdTools() {
	if r.o.Tools == nil {
		r.say(r.st.dim("no tool list available"))
		return
	}
	for _, s := range r.o.Tools.Specs() {
		r.say(fmt.Sprintf("  %-12s %s", clean(s.Name), r.st.dim(clip(firstLine(clean(s.Description)), 100))))
	}
}
