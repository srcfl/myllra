package core

// What the server tells clients about their own version and about its address, so that every
// client stays up to date: the newest release (which myllra update installs), the oldest
// release the server supports, and the server's own address. GET /api/v1/version gives it to
// anyone, a header on every answer gives it to the command line, and the update of who (REST
// and MCP) says it to the caller in a sentence, with what to do.

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/version"
)

// DefaultMinClient is the oldest myllra the server supports when MYLLRA_CLIENT_MIN does not say:
// the first release under the name myllra.
const DefaultMinClient = "0.4.0"

// noticedAbove is how many sessions ClientPolicy remembers a notice for before it forgets them
// all; each then gets the notice once more.
const noticedAbove = 10_000

// ClientPolicy is what the server tells clients about their version and its address. The zero
// value, and a nil *ClientPolicy, mean: the newest release is this build, the oldest supported
// is DefaultMinClient, and the address is unknown. Safe for concurrent use.
type ClientPolicy struct {
	// Min is the oldest myllra the server supports; "" means DefaultMinClient.
	Min string
	// Pinned is the newest release as MYLLRA_CLIENT_LATEST sets it; "" leaves it to the
	// releases feed, else this build.
	Pinned string
	// Canonical is the server's address (MYLLRA_PUBLIC_URL when it is set), without a trailing
	// slash; "" when the server does not know it.
	Canonical string

	released atomic.Pointer[string]

	mu      sync.Mutex
	noticed map[clientSession]string
}

// SetReleased records the newest release the releases feed names. A version that does not
// parse is ignored.
func (p *ClientPolicy) SetReleased(v string) {
	if p == nil {
		return
	}
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if _, _, _, ok := api.VersionTriple(v); !ok {
		return
	}
	p.released.Store(&v)
}

// Latest is the newest release: MYLLRA_CLIENT_LATEST, else what the releases feed last named,
// else this build's version.
func (p *ClientPolicy) Latest() string {
	if p == nil {
		return version.Version
	}
	if p.Pinned != "" {
		return p.Pinned
	}
	if v := p.released.Load(); v != nil {
		return *v
	}
	return version.Version
}

// MinVersion is the oldest myllra the server supports.
func (p *ClientPolicy) MinVersion() string {
	if p == nil || p.Min == "" {
		return DefaultMinClient
	}
	return p.Min
}

// CanonicalURL is the server's address, nil when it does not know it.
func (p *ClientPolicy) CanonicalURL() *string {
	if p == nil || p.Canonical == "" {
		return nil
	}
	v := p.Canonical
	return &v
}

// Info is GET /api/v1/version.
func (p *ClientPolicy) Info() api.VersionInfo {
	return api.VersionInfo{
		Server:       version.Version,
		Latest:       p.Latest(),
		Min:          p.MinVersion(),
		CanonicalURL: p.CanonicalURL(),
		Command:      api.UpdateCommand,
	}
}

// StatusOf is where a myllra version stands: current, behind, unsupported, or unknown when
// there is none or it does not parse.
func (p *ClientPolicy) StatusOf(current *string) string {
	if current == nil {
		return api.ClientUnknown
	}
	if under, ok := api.IsBehind(*current, p.MinVersion()); ok && under {
		return api.ClientUnsupported
	}
	behind, ok := api.IsBehind(*current, p.Latest())
	switch {
	case !ok:
		return api.ClientUnknown
	case behind:
		return api.ClientBehind
	}
	return api.ClientCurrent
}

// SameHost reports whether a request that reached host (its Host header) reached the server at
// its address. It is true when the server does not know its address, or host is empty.
func (p *ClientPolicy) SameHost(host string) bool {
	canonical := p.CanonicalURL()
	if canonical == nil || host == "" {
		return true
	}
	u, err := url.Parse(*canonical)
	if err != nil || u.Host == "" {
		return true
	}
	return hostKey(host, u.Scheme) == hostKey(u.Host, u.Scheme)
}

// hostKey is a host in lower case, without the port its scheme takes by default.
func hostKey(host, scheme string) string {
	host = asciiLower(strings.TrimSpace(host))
	switch {
	case scheme == "https" && strings.HasSuffix(host, ":443"):
		return strings.TrimSuffix(host, ":443")
	case scheme == "http" && strings.HasSuffix(host, ":80"):
		return strings.TrimSuffix(host, ":80")
	}
	return host
}

// Update is the update of who for a request from the myllra version current (nil when it came
// from no myllra) that reached the server at host.
func (p *ClientPolicy) Update(current *string, host string) api.ClientUpdate {
	u := api.ClientUpdate{
		Current:      current,
		Latest:       p.Latest(),
		Min:          p.MinVersion(),
		Status:       p.StatusOf(current),
		CanonicalURL: p.CanonicalURL(),
		URLOK:        p.SameHost(host),
		Command:      api.UpdateCommand,
	}
	u.Message = updateMessage(u, host)
	return u
}

func updateMessage(u api.ClientUpdate, host string) string {
	var text string
	switch u.Status {
	case api.ClientUnsupported:
		text = fmt.Sprintf("This session runs myllra %s, older than %s, the oldest this server supports. "+
			"Run `%s` now.", *u.Current, u.Min, api.UpdateCommand)
	case api.ClientBehind:
		text = fmt.Sprintf("This session runs myllra %s; %s is out. Run `%s`.", *u.Current, u.Latest, api.UpdateCommand)
	case api.ClientCurrent:
		text = fmt.Sprintf("This session runs myllra %s, the newest release.", *u.Current)
	default:
		text = fmt.Sprintf("This session runs no myllra command line that the server can see. If you "+
			"use one, keep it at %s: run `%s`.", u.Latest, api.UpdateCommand)
	}
	if !u.URLOK {
		text += fmt.Sprintf(" It reaches Myllra at %s, but Myllra's address is %s: use that instead "+
			"(MCP: %s/mcp; command line: url in its config file, or MYLLRA_URL).",
			host, *u.CanonicalURL, *u.CanonicalURL)
	}
	return text
}

// NeedsNotice reports whether u is worth telling the caller about unasked: its myllra is behind
// or unsupported, or it reaches the server at another address.
func NeedsNotice(u api.ClientUpdate) bool {
	return !u.URLOK || u.Status == api.ClientBehind || u.Status == api.ClientUnsupported
}

// NoticeOnce reports whether the session of agentID has not yet had the notice that u gives,
// and marks it given. A session hears each notice once per process: once per release, and
// once per address it uses.
func (p *ClientPolicy) NoticeOnce(agentID int64, session string, u api.ClientUpdate) bool {
	if p == nil || !NeedsNotice(u) {
		return false
	}
	key := clientSession{agentID: agentID, session: session}
	what := u.Status + " " + u.Latest + " " + fmt.Sprint(u.URLOK)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.noticed == nil || len(p.noticed) >= noticedAbove {
		p.noticed = map[clientSession]string{}
	}
	if p.noticed[key] == what {
		return false
	}
	p.noticed[key] = what
	return true
}
