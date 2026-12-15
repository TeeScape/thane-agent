package jobs

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Notify sends one short message after a run when some job needs a look.
// It carries job names, statuses and report file names only: never the
// model's answers, the input, or detail lines (which can quote a failing
// command's error output).
type Notify struct {
	// URL receives a POST. With format "ntfy" (the default) the body is
	// plain text, as ntfy.sh and similar services take it; with "json"
	// it is {"text": ..., "content": ..., "results": [...]}, which Slack
	// and Discord incoming webhooks accept.
	URL    string `json:"url"`
	Format string `json:"format,omitempty"`
	// On lists the statuses worth a message (default: failed, flagged,
	// escalated, check, partial).
	On []string `json:"on,omitempty"`
	// TokenEnv names an environment variable holding a bearer token, so
	// the token itself never sits in the jobs file.
	TokenEnv string `json:"token_env,omitempty"`
	// Always sends a message after every run, even when all went well.
	Always bool `json:"always,omitempty"`
}

const (
	FormatNtfy = "ntfy"
	FormatJSON = "json"
)

var defaultNotifyOn = []string{StatusFailed, StatusFlagged, StatusEscalated, StatusCheck, StatusPartial}

var allStatuses = []string{StatusOK, StatusEscalated, StatusFlagged, StatusPartial, StatusCheck, StatusSkipped, StatusFailed}

func (n *Notify) normalize() error {
	n.URL = strings.TrimSpace(n.URL)
	u, err := url.Parse(n.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return fmt.Errorf(`notify: "url" must be an http(s) URL`)
	}
	if u.User != nil {
		return errors.New(`notify: put no password in "url"; use "token_env"`)
	}
	switch n.Format {
	case "":
		n.Format = FormatNtfy
	case FormatNtfy, FormatJSON:
	default:
		return fmt.Errorf("notify: format %q: want %q or %q", n.Format, FormatNtfy, FormatJSON)
	}
	if len(n.On) == 0 {
		n.On = defaultNotifyOn
	}
	for _, s := range n.On {
		if !contains(allStatuses, s) {
			return fmt.Errorf("notify: unknown status %q in \"on\" (known: %s)", s, strings.Join(allStatuses, ", "))
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// notifyItem is one job in a message.
type notifyItem struct {
	Job    string `json:"job"`
	Status string `json:"status"`
	Report string `json:"report,omitempty"`
}

// message builds the title and text for results, or ok=false when none
// of them is worth a message.
func (n *Notify) message(results []Result, host string) (title, text string, items []notifyItem, ok bool) {
	for _, r := range results {
		if !contains(n.On, r.Status) && !n.Always {
			continue
		}
		it := notifyItem{Job: r.Job, Status: r.Status}
		if r.Report != "" {
			it.Report = filepath.Join(filepath.Base(filepath.Dir(r.Report)), filepath.Base(r.Report))
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return "", "", nil, false
	}
	need := 0
	for _, it := range items {
		if contains(n.On, it.Status) {
			need++
		}
	}
	title = fmt.Sprintf("thane jobs on %s: %d to look at", host, need)
	if need == 0 {
		title = fmt.Sprintf("thane jobs on %s: all fine", host)
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "%s: %s", it.Job, it.Status)
		if it.Report != "" {
			fmt.Fprintf(&b, " - %s", it.Report)
		}
		b.WriteByte('\n')
	}
	return title, strings.TrimSpace(b.String()), items, true
}

// send posts the message. A failed notification never fails the run.
func (n *Notify) send(ctx context.Context, client *http.Client, results []Result) (bool, error) {
	host, _ := os.Hostname()
	if host == "" {
		host = "this machine"
	}
	title, text, items, ok := n.message(results, host)
	if !ok {
		return false, nil
	}
	var body []byte
	ctype := "text/plain; charset=utf-8"
	if n.Format == FormatJSON {
		var err error
		body, err = json.Marshal(map[string]any{
			"text":    title + "\n" + text,
			"content": title + "\n" + text,
			"results": items,
		})
		if err != nil {
			return false, err
		}
		ctype = "application/json"
	} else {
		body = []byte(text)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", ctype)
	if n.Format == FormatNtfy {
		req.Header.Set("Title", title) // ntfy; other services ignore it
		req.Header.Set("Tags", "robot")
	}
	if n.TokenEnv != "" {
		tok := strings.TrimSpace(os.Getenv(n.TokenEnv))
		if tok == "" {
			return false, fmt.Errorf("notify: $%s is empty", n.TokenEnv)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if client == nil {
		client = &http.Client{}
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		// Only a category: the error text can hold the URL (a webhook URL
		// is often the secret) or a server-chosen redirect target.
		u, _ := url.Parse(n.URL)
		return false, fmt.Errorf("notify: sending to %s failed: %s", u.Hostname(), errKind(err))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return false, fmt.Errorf("notify: HTTP %d", resp.StatusCode)
	}
	return true, nil
}

// SendTestNotification sends a test message through f's notify settings.
func SendTestNotification(ctx context.Context, f *File, client *http.Client) error {
	if f.Notify == nil {
		return errors.New(`no "notify" in the jobs file`)
	}
	n := *f.Notify
	n.Always = true
	_, err := n.send(ctx, client, []Result{{Job: "test", Kind: KindSummarize, Status: StatusOK}})
	return err
}

// errKind names the kind of a request error without its text.
func errKind(err error) string {
	var dns *net.DNSError
	var op *net.OpError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded), os.IsTimeout(err):
		return "timed out"
	case errors.As(err, &dns):
		if dns.IsNotFound {
			return "host not found"
		}
		return "DNS lookup failed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &cert):
		return "TLS certificate not trusted"
	case errors.As(err, &op):
		return "network error (" + op.Op + ")"
	default:
		return "request error"
	}
}
