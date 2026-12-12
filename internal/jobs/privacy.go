package jobs

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/TeeScape/thane-agent/internal/config"
)

// ollamaDefaultBase is the ollama adapter's base URL when none is set.
const ollamaDefaultBase = "http://127.0.0.1:11434"

// CheckLocal returns nil when the provider entry sends requests only to
// this machine (a loopback address) or to a host the user listed in
// private_hosts. Hosted APIs and the Claude Code CLI never qualify.
func CheckLocal(name string, e config.ProviderEntry, privateHosts []string) error {
	base := strings.TrimSpace(e.BaseURL)
	switch e.Type {
	case config.TypeOllama:
		if base == "" {
			base = ollamaDefaultBase
		}
	case config.TypeOpenAI:
		if base == "" {
			return fmt.Errorf("provider %q sends data to the OpenAI API, not this machine", name)
		}
	default:
		return fmt.Errorf("provider %q (type %s) sends data to a hosted service; private jobs need a local model such as ollama", name, e.Type)
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("provider %q: cannot read base_url %q", name, base)
	}
	host := strings.ToLower(u.Hostname())
	if isLoopbackHost(host) {
		return nil
	}
	for _, h := range privateHosts {
		if strings.EqualFold(strings.TrimSpace(h), host) {
			return nil
		}
	}
	return fmt.Errorf("provider %q sends data to %s, which is not this machine; add it to \"private_hosts\" only if you trust it with private data", name, host)
}

func isLoopbackHost(host string) bool {
	// Only the literal name: Go's proxy bypass covers "localhost" and
	// loopback IPs, not other *.localhost names, and resolving those is
	// up to the system.
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// locality describes where a provider's requests go, for reports.
func locality(name string, e config.ProviderEntry, privateHosts []string) string {
	if CheckLocal(name, e, privateHosts) == nil {
		return "this machine"
	}
	return "leaves this machine"
}
