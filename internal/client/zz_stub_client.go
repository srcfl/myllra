package client

import (
	"context"
	"net/http"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/version"
)

// UserAgent is what every request says it is.
var UserAgent = "myllra/" + version.Version

const (
	ConnectTimeout = 10 * time.Second
	RequestTimeout = 30 * time.Second
	// WaitTimeout: the server holds a wait for up to 25 seconds; the rest leaves room for the
	// trip.
	WaitTimeout = 40 * time.Second
)

// Reply is a parsed answer and the body it came in.
type Reply[T any] struct {
	Value T
	Body  string
}

// ErrorKind tells the failures apart.
type ErrorKind int

const (
	// ErrSetup: the request could not be made (a bad url, a key that cannot go in a header).
	ErrSetup ErrorKind = iota
	// ErrNetwork: no answer (unreachable, broken connection, timeout).
	ErrNetwork
	// ErrAPI: the server answered with its own error body.
	ErrAPI
	// ErrStatus: a status and a body that is not Myllra's, such as a proxy's page.
	ErrStatus
	// ErrAnswer: a success whose body this client could not read; JSON holds it when it is
	// at least JSON, so --json can still print it.
	ErrAnswer
)

// Error is why a call failed. Error() is the one line the command line prints, as the Rust
// build's Display wrote it.
type Error struct {
	Kind    ErrorKind
	Message string // setup, network (the innermost cause), answer (the problem)
	Status  int
	Detail  *api.ErrorDetail
	JSON    *string
	Cause   error
}

func (e *Error) Error() string { panic("not ported: client") }
func (e *Error) Unwrap() error { return e.Cause }

// Code is the server's error code, if it sent one.
func (e *Error) Code() string { panic("not ported: client") }

// IsTransient reports whether trying again may help: no answer, or a 5xx.
func (e *Error) IsTransient() bool { panic("not ported: client") }

// TokenSource renews a token that stopped working (refactor: the Rust Client read and wrote the
// config file itself). Renew returns the new token, or "" with nil when it cannot renew.
type TokenSource interface {
	// ExpiresAt is when the current token stops working, seconds since 1970; 0 when unknown.
	ExpiresAt() int64
	Renew(ctx context.Context, used string) (token string, expiresAt int64, err error)
}

// Client is a connection to one server with one bearer token and one session label. Copies made
// with WithSession, ActingAs and Bridging share the token, so one that is renewed is the one
// they all send next. Never log it.
type Client struct {
	http    *http.Client
	stream  *http.Client
	base    string
	session string
	agent   *string
	bridge  *string
	auth    *tokenBox
}

type tokenBox struct{}

// New makes a client. url may carry a path prefix and a trailing slash; token is an agent key
// or the admin token.
func New(url, token, session string) (*Client, error) { panic("not ported: client") }

// RenewingFrom lets the client renew its token through src.
func (c *Client) RenewingFrom(src TokenSource) *Client { panic("not ported: client") }

// Bridging sends Myllra-Bridge with this build's version and the adapters.
func (c *Client) Bridging(adapters []string) *Client { panic("not ported: client") }

// WithSession is the same client in another session.
func (c *Client) WithSession(session string) (*Client, error) { panic("not ported: client") }

// ActingAs sends Myllra-Agent.
func (c *Client) ActingAs(agent string) (*Client, error) { panic("not ported: client") }

// Event is one message from the stream, with its SSE id.
type Event struct {
	ID      int64
	Message api.Message
}

// Follow opens GET /api/v1/stream (from lastEventID when set) and calls fn for each message
// event until ctx ends, fn fails or the stream breaks. A 401 renews the token once.
func (c *Client) Follow(ctx context.Context, lastEventID *int64, fn func(Event) error) error {
	panic("not ported: client")
}

// ParseSSEMessage reads one SSE block of event message (wait.rs parse_sse_message).
func ParseSSEMessage(block string) (int64, api.Message, bool) { panic("not ported: client") }

// ParseSemver and IsNewerVersion compare release versions for myllra update.
func ParseSemver(raw string) (major, minor, patch uint64, ok bool) { panic("not ported: client") }
func IsNewerVersion(candidate, local string) bool                  { panic("not ported: client") }

// ---- config.rs ----

// FileConfig is the config file (TOML): ~/.config/myllra/config.toml.
type FileConfig struct {
	URL    *string             `toml:"url,omitempty"`
	Key    *string             `toml:"key,omitempty"`
	Agents map[string]AgentKey `toml:"agents,omitempty"`
}

// AgentKey is one agent's key in the config file, with what renews it after an OAuth login.
type AgentKey struct {
	Key           string  `toml:"key"`
	RefreshToken  *string `toml:"refresh_token,omitempty"`
	ClientID      *string `toml:"client_id,omitempty"`
	TokenEndpoint *string `toml:"token_endpoint,omitempty"`
	ExpiresAt     *int64  `toml:"expires_at,omitempty"`
}

// RefreshSource is where a key that can be renewed lives; it is the TokenSource of a login.
type RefreshSource struct {
	ConfigPath string
	Agent      string
	ExpiresAt  *int64
}

// Target is the server, the token and the agent a run uses.
type Target struct {
	URL     string
	Token   string
	Agent   *string
	Refresh *RefreshSource
}

const (
	NoURL        = "no server address: run myllra login --url URL, or set MYLLRA_URL and MYLLRA_KEY"
	NoKey        = "no key: run myllra login --url URL, or set MYLLRA_KEY"
	NoAdminToken = "myllra admin needs the admin token in MYLLRA_ADMIN_TOKEN"
)

func ExpectedAgent(flag *string, env cmdenv.Env) (*string, error)  { panic("not ported: client") }
func ConfigPath(env cmdenv.Env) (string, bool)                     { panic("not ported: client") }
func ReadFile(path string) (FileConfig, error)                     { panic("not ported: client") }
func WriteFile(path string, cfg *FileConfig) error                 { panic("not ported: client") }
func AgentTarget(g *cmdenv.Global, env cmdenv.Env) (Target, error) { panic("not ported: client") }
func AdminTarget(flagURL *string, env cmdenv.Env) (Target, error)  { panic("not ported: client") }
func LoginURL(flagURL *string, env cmdenv.Env) (string, error)     { panic("not ported: client") }
func SameServer(a, b string) bool                                  { panic("not ported: client") }
func Session(flag *string, env cmdenv.Env) string                  { panic("not ported: client") }
func DefaultLabel(host string, cwd *string) string                 { panic("not ported: client") }
func CleanSession(raw string) (string, bool)                       { panic("not ported: client") }
func UnixNow() int64                                               { return time.Now().Unix() }

// WritePrivateBytes writes a file only its owner can read (0600), through a temporary file and
// a rename, creating the folder (0700).
func WritePrivateBytes(path string, b []byte) error { panic("not ported: client") }

// ---- oauth.rs ----

// LoginMode is how myllra login --oauth gets the code back.
type LoginMode int

const (
	LoginAuto LoginMode = iota
	LoginLocal
	LoginRemote
)

// OAuthTokens is what a sign-in gives. Never log it.
type OAuthTokens struct {
	AccessToken   string
	RefreshToken  *string
	ClientID      string
	TokenEndpoint string
	ExpiresAt     *int64
}

// AgentKey is the config file entry for these tokens.
func (t *OAuthTokens) AgentKey() AgentKey { panic("not ported: client") }

// OAuthLogin signs in through the server's broker in the browser.
func OAuthLogin(ctx context.Context, r *cmdenv.Run, serverURL string, mode LoginMode, agent *string) (*OAuthTokens, error) {
	panic("not ported: client")
}
