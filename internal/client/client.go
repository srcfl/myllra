package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/tlsx"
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

// renewBefore is how long before its expiry the command line renews a token, in seconds.
const renewBefore = 60

// Reply is a parsed answer and the body it came in.
type Reply[T any] struct {
	Value T
	Body  string
}

// Client is a connection to one server with one bearer token and one session label. Copies made
// with WithSession, ActingAs and Bridging share the token, so one that is renewed is the one
// they all send next. Never log it.
type Client struct {
	http *http.Client
	// base is the server's address without a trailing slash, path prefix included; origin is
	// its scheme, host and port, which is what an error names.
	base   string
	origin string
	// urlFrom is where base came from (URLFrom); "" when the caller did not say.
	urlFrom string
	session string
	agent   *string
	bridge  *string
	auth    *tokenBox
	// notes is where the note that the server runs a newer version goes; env says whether
	// MYLLRA_NO_UPDATE_CHECK is set.
	notes io.Writer
	env   cmdenv.Env
	// quiet is how long a stream may send nothing before Follow gives up on it.
	quiet time.Duration
}

// String names the server, never the token.
func (c *Client) String() string { return "client for " + c.origin }

// LogValue keeps the token out of the logs.
func (c *Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// tokenBox is the bearer token the copies of a client share, and what renews it.
type tokenBox struct {
	mu        sync.RWMutex
	token     string
	expiresAt int64 // seconds since 1970; 0 when not known
	src       TokenSource
	// renewing lets one renewal run at a time within this process; the file lock covers
	// other processes.
	renewing chan struct{}
}

func newTokenBox(token string, src TokenSource) *tokenBox {
	b := &tokenBox{token: token, src: src, renewing: make(chan struct{}, 1)}
	if src != nil {
		b.expiresAt = src.Expiry()
	}
	return b
}

func (b *tokenBox) current() (token string, expiresAt int64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.token, b.expiresAt
}

// renew renews the token after failed was refused: true when there is a new token to try,
// false when there is no way to renew.
func (b *tokenBox) renew(ctx context.Context, failed string) (bool, error) {
	if b.src == nil {
		return false, nil
	}
	select {
	case b.renewing <- struct{}{}:
	case <-ctx.Done():
		return false, networkError(ctx.Err(), "")
	}
	defer func() { <-b.renewing }()
	if token, _ := b.current(); token != failed {
		// Another call renewed it while this one waited.
		return true, nil
	}
	token, expiresAt, err := b.src.Renew(ctx, failed)
	if err != nil {
		return false, &Error{Kind: ErrSetup, Message: failMessage(err), Cause: err}
	}
	if token == "" {
		return false, nil
	}
	if !visibleASCII("Bearer " + token) {
		return false, setupError("the key holds characters that cannot go in a header")
	}
	b.mu.Lock()
	b.token, b.expiresAt = token, expiresAt
	b.mu.Unlock()
	return true, nil
}

// renewIfDue renews the token before it runs out, when the file said when that is. A failure is
// left for the request to find: the token may still be good, and if it is not, the 401 renews
// again and reports why.
func (b *tokenBox) renewIfDue(ctx context.Context) {
	token, expiresAt := b.current()
	if b.src == nil || expiresAt == 0 || saturatingAdd(UnixNow(), renewBefore) < expiresAt {
		return
	}
	_, _ = b.renew(ctx, token)
}

// New makes a client. url may carry a path prefix and a trailing slash; token is an agent key
// or the admin token.
func New(url, token, session string) (*Client, error) {
	base, err := parseHTTPURL(strings.TrimSpace(url))
	if err != nil {
		return nil, setupError(rustcompat.Debug(render.CleanLine(url)) + " is not an http or https address")
	}
	if !visibleASCII("Bearer " + token) {
		return nil, setupError("the key holds characters that cannot go in a header")
	}
	// As raw UTF-8: a label may hold any letter, and the server reads the header's bytes as
	// UTF-8.
	if !headerBytes(session) {
		return nil, setupError("the session label holds characters that cannot go in a header")
	}
	return &Client{
		http:    sharedHTTP(),
		base:    pathBase(base),
		origin:  origin(base),
		session: session,
		auth:    newTokenBox(token, nil),
		notes:   os.Stderr,
		env:     os.LookupEnv,
	}, nil
}

// RenewingFrom lets the client renew its token through src when the server says it has run
// out (401), and before that when src says when it does. A nil src leaves a client that does
// not renew.
func (c *Client) RenewingFrom(src TokenSource) *Client {
	if v := reflect.ValueOf(src); src != nil && v.Kind() == reflect.Pointer && v.IsNil() {
		src = nil
	}
	token, _ := c.auth.current()
	other := *c
	other.auth = newTokenBox(token, src)
	return &other
}

// Bridging sends Myllra-Bridge with this build's version and the adapters.
func (c *Client) Bridging(adapters []string) *Client {
	value := version.Version
	if len(adapters) > 0 {
		value += "; adapter=" + strings.Join(adapters, ",")
	}
	other := *c
	other.bridge = nil
	if visibleASCII(value) {
		other.bridge = &value
	}
	return &other
}

// WithSession is the same client in another session.
func (c *Client) WithSession(session string) (*Client, error) {
	if !headerBytes(session) {
		return nil, setupError("the session label holds characters that cannot go in a header")
	}
	other := *c
	other.session = session
	return &other, nil
}

// ActingAs sends Myllra-Agent. The server then refuses the token if it belongs to another agent,
// so a tool that picked up another tool's key stops at its first call instead of speaking in
// that agent's name.
func (c *Client) ActingAs(agent string) (*Client, error) {
	if !visibleASCII(agent) {
		return nil, setupError("the agent's handle holds characters that cannot go in a header")
	}
	other := *c
	other.agent = &agent
	return &other, nil
}

// NotesTo sends the note that the server runs a newer version to w, and reads
// MYLLRA_NO_UPDATE_CHECK through env. Without it the note goes to standard error and the
// process environment is read, as the Rust build did.
func (c *Client) NotesTo(w io.Writer, env cmdenv.Env) *Client {
	other := *c
	other.notes, other.env = w, env
	return &other
}

var (
	transportOnce sync.Once
	httpClient    *http.Client
)

// sharedHTTP is one HTTP client for every Client of the process, so connections are reused.
// Its limits come from contexts, per request. Like the Rust build's (tlsx.Transport): Mozilla's
// roots alone, HTTP/1.1, the proxy from the environment, no compression, 10 seconds to connect.
func sharedHTTP() *http.Client {
	transportOnce.Do(func() {
		httpClient = &http.Client{Transport: tlsx.Transport(ConnectTimeout)}
	})
	return httpClient
}

// request is one call: method, the path under /api/v1 as segments, the query, a JSON body.
type request struct {
	method   string
	segments []string
	query    string
	body     []byte
	timeout  time.Duration
	// contentType is the body's type; empty means application/json.
	contentType string
	// raw, when not nil, gets a successful answer's bytes and headers as they came.
	raw *rawAnswer
}

// rawAnswer is a successful answer as it came, for a route whose answer is not JSON.
type rawAnswer struct {
	body   []byte
	header http.Header
}

func get(segments ...string) *request { return &request{method: http.MethodGet, segments: segments} }

// withBody is a call with body as JSON; a nil request is its zero value, as {} is for the
// routes whose body may be empty.
func withBody(method string, body any, segments ...string) (*request, error) {
	if v := reflect.ValueOf(body); v.Kind() == reflect.Pointer && v.IsNil() {
		body = reflect.New(v.Type().Elem()).Interface()
	}
	b, err := jsonx.Marshal(body)
	if err != nil {
		return nil, setupError("could not write the request: " + err.Error())
	}
	return &request{method: method, segments: segments, body: b}, nil
}

func (r *request) withQuery(q any) (*request, error) {
	query, err := encodeQuery(q)
	if err != nil {
		return nil, setupError("could not write the query: " + err.Error())
	}
	r.query = query
	return r, nil
}

// url is the address of a route under /api/v1; each segment is percent-encoded on its own, so a
// / in a channel name cannot reach another route.
func (c *Client) url(segments []string, query string) string {
	var all []string
	for _, s := range strings.Split(api.APIPrefix, "/") {
		if s != "" {
			all = append(all, s)
		}
	}
	u := joinSegments(c.base, append(all, segments...)...)
	if query != "" {
		u += "?" + query
	}
	return u
}

// identify sets the headers that say who is calling: the token, this build, the session and,
// when the client knows it, the agent the token should belong to.
func (c *Client) identify(h http.Header, token string) {
	h.Set("Authorization", "Bearer "+token)
	h.Set("User-Agent", UserAgent)
	h.Set("Accept", "*/*")
	h.Set(api.SessionHeader, c.session)
	if c.bridge != nil {
		h.Set(api.BridgeHeader, *c.bridge)
	}
	if c.agent != nil {
		h.Set(api.AgentHeader, *c.agent)
	}
}

// send sends r; when the server refuses the token and this client can renew it, it renews it
// and sends r once more with the new one. It returns the status and body of a success.
func (c *Client) send(ctx context.Context, r *request) (int, string, error) {
	if c.auth.src == nil {
		token, _ := c.auth.current()
		return c.sendOnce(ctx, r, token)
	}
	c.auth.renewIfDue(ctx)
	used, _ := c.auth.current()
	status, body, err := c.sendOnce(ctx, r, used)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
		renewed, rerr := c.auth.renew(ctx, used)
		if rerr != nil {
			return 0, "", rerr
		}
		if !renewed {
			return status, body, err
		}
		token, _ := c.auth.current()
		return c.sendOnce(ctx, r, token)
	}
	return status, body, err
}

func (c *Client) sendOnce(ctx context.Context, r *request, token string) (int, string, error) {
	timeout := r.timeout
	if timeout == 0 {
		timeout = RequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if r.body != nil {
		body = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.url(r.segments, r.query), body)
	if err != nil {
		return 0, "", &Error{Kind: ErrSetup, Message: "could not make the request: " + err.Error(), Cause: err}
	}
	c.identify(req.Header, token)
	if r.body != nil {
		contentType := r.contentType
		if contentType == "" {
			contentType = "application/json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", networkError(err, c.origin)
	}
	defer resp.Body.Close()
	c.noteNewerServer(resp.Header)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", networkError(err, "")
	}
	if r.raw != nil && resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		r.raw.body, r.raw.header = raw, resp.Header
		return resp.StatusCode, "", nil
	}
	text := rustcompat.Lossy(raw)
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp.StatusCode, text, nil
	}
	return 0, "", answerError(resp.StatusCode, text)
}

// answerError is the error for a status that is not a success: the server's own error when the
// body is one, else only the status.
func answerError(status int, body string) *Error {
	if detail := errorDetail(body); detail != nil {
		return &Error{Kind: ErrAPI, Status: status, Detail: detail}
	}
	return &Error{Kind: ErrStatus, Status: status}
}

// call sends r and reads the answer as T.
func call[T any](ctx context.Context, c *Client, r *request, err error) (Reply[T], error) {
	var reply Reply[T]
	if err != nil {
		return reply, err
	}
	status, body, err := c.send(ctx, r)
	if err != nil {
		return reply, err
	}
	if problem, isJSON := parse(body, &reply.Value); problem != "" {
		e := &Error{Kind: ErrAnswer, Status: status, Message: problem}
		if isJSON {
			e.JSON = &body
		}
		return Reply[T]{}, e
	}
	reply.Body = body
	return reply, nil
}

// callEmpty is for routes that answer 204. A body, if any, is ignored.
func (c *Client) callEmpty(ctx context.Context, r *request, err error) error {
	if err != nil {
		return err
	}
	_, _, err = c.send(ctx, r)
	return err
}

// updateNoted and addressNoted make each note about this command line come once per process.
var updateNoted, addressNoted atomic.Bool

// noteNewerServer says, once each, that this command line is older than the newest release (or
// than the oldest the server supports), and that it reaches the server at another address than
// the server's own. MYLLRA_NO_UPDATE_CHECK silences both.
func (c *Client) noteNewerServer(h http.Header) {
	for _, name := range []string{"MYLLRA_NO_UPDATE_CHECK", "MYLLER_NO_UPDATE_CHECK"} {
		if _, set := c.env(name); set {
			return
		}
	}
	c.noteUpdate(h)
	c.noteAddress(h)
}

// headerVersion is a version header's value, "" when it is missing or not printable.
func headerVersion(h http.Header, name string) string {
	v := h.Get(name)
	if !visibleASCII(v) {
		return ""
	}
	return v
}

func (c *Client) noteUpdate(h http.Header) {
	latest := headerVersion(h, api.ClientLatestHeader)
	if latest == "" {
		// A server from before 0.13.0 says only its own version.
		server := headerVersion(h, api.ServerVersionHeader)
		if server == "" || !IsNewerVersion(server, version.Version) || updateNoted.Swap(true) {
			return
		}
		fmt.Fprintf(c.notes, "myllra: server runs v%s (this CLI is v%s); run 'myllra update' to upgrade.\n", server, version.Version)
		return
	}
	switch minimum := headerVersion(h, api.ClientMinHeader); {
	case minimum != "" && IsNewerVersion(minimum, version.Version):
		if !updateNoted.Swap(true) {
			fmt.Fprintf(c.notes, "myllra: this CLI is v%s, older than v%s, the oldest the server supports; "+
				"run 'myllra update' now.\n", version.Version, minimum)
		}
	case IsNewerVersion(latest, version.Version):
		if !updateNoted.Swap(true) {
			fmt.Fprintf(c.notes, "myllra: v%s is out (this CLI is v%s); run 'myllra update' to upgrade.\n", latest, version.Version)
		}
	}
}

func (c *Client) noteAddress(h http.Header) {
	canonical := h.Get(api.CanonicalURLHeader)
	if canonical == "" || !visibleASCII(canonical) {
		return
	}
	u, err := parseHTTPURL(canonical)
	if err != nil || SameServer(pathBase(u), c.base) || addressNoted.Swap(true) {
		return
	}
	var fix string
	switch c.urlFrom {
	case "":
		fix = "use that address"
	case URLFromFlag:
		fix = "pass --url " + canonical
	case URLFromEnv:
		fix = "set MYLLRA_URL to " + canonical
	default:
		fix = fmt.Sprintf("set url = %s in %s", rustcompat.Debug(canonical), c.urlFrom)
	}
	fmt.Fprintf(c.notes, "myllra: this CLI reaches Myllra at %s, but its address is %s; %s.\n",
		render.CleanLine(c.base), render.CleanLine(canonical), render.CleanLine(fix))
}

// Where a client's address came from, for URLFrom; any other value is the config file's path.
const (
	URLFromFlag = "--url"
	URLFromEnv  = "MYLLRA_URL"
)

// URLFrom says where the client's address came from (URLFromFlag, URLFromEnv or the config
// file's path), so that the note about another address says what to change.
func (c *Client) URLFrom(where string) *Client {
	other := *c
	other.urlFrom = where
	return &other
}

// parse reads a success body into v, first taking out what a newer server may add that this
// client does not know. It returns what failed, "" when nothing did, and whether the body was
// JSON at all.
func parse(body string, v any) (problem string, isJSON bool) {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return err.Error(), false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "trailing characters", false
	}
	value = dropUnknownReasons(value)
	clean, err := json.Marshal(value)
	if err != nil {
		return err.Error(), true
	}
	if err := json.Unmarshal(clean, v); err != nil {
		return err.Error(), true
	}
	return "", true
}

// dropUnknownReasons: why only explains a delivery and is never shown, so a reason this client
// does not know is dropped rather than failing the whole answer. api.Why decides what is known.
func dropUnknownReasons(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if reasons, ok := item.([]any); ok && key == "why" {
				kept := []any{}
				for _, r := range reasons {
					if s, ok := r.(string); ok && knownWhy(s) {
						kept = append(kept, r)
					}
				}
				v[key] = kept
			} else {
				v[key] = dropUnknownReasons(item)
			}
		}
	case []any:
		for i, item := range v {
			v[i] = dropUnknownReasons(item)
		}
	}
	return value
}

func knownWhy(s string) bool {
	var w api.Why
	_ = w.UnmarshalText([]byte(s))
	return w != api.WhyUnknown
}

// errorDetail is the server's error. If the whole body does not parse, for instance because the
// claim in it has a state this client does not know, the code and message still do.
func errorDetail(body string) *api.ErrorDetail {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &top) != nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(top["error"], &fields) != nil || fields == nil {
		return nil
	}
	code, ok1 := jsonString(fields["code"])
	message, ok2 := jsonString(fields["message"])
	if !ok1 || !ok2 {
		return nil
	}
	detail := &api.ErrorDetail{Code: code, Message: message}
	if raw := fields["claim"]; hasFields(raw, claimFields...) {
		var claim api.Claim
		if json.Unmarshal(raw, &claim) == nil {
			detail.Claim = &claim
		}
	}
	return detail
}

// claimFields are the fields a claim must have; the others may be missing.
var claimFields = []string{"message_id", "agent", "owner", "session", "state", "claimed_at", "expires_at"}

// hasFields reports whether raw is an object with each of names, none of them null.
func hasFields(raw json.RawMessage, names ...string) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false
	}
	for _, name := range names {
		v, ok := obj[name]
		if !ok || string(v) == "null" {
			return false
		}
	}
	return true
}

func jsonString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	return s, json.Unmarshal(raw, &s) == nil
}

// ParseSemver and IsNewerVersion compare release versions for myllra update.
func ParseSemver(raw string) (major, minor, patch uint64, ok bool) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "v")
	core := trimmed
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	var nums [3]uint64
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return 0, 0, 0, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], true
}

func IsNewerVersion(candidate, local string) bool {
	c1, c2, c3, ok1 := ParseSemver(candidate)
	l1, l2, l3, ok2 := ParseSemver(local)
	if !ok1 || !ok2 {
		return false
	}
	if c1 != l1 {
		return c1 > l1
	}
	if c2 != l2 {
		return c2 > l2
	}
	return c3 > l3
}

// ---- URLs and headers ----

// parseURL parses raw as the WHATWG parser the Rust build used would: C0 controls and spaces
// at the ends are dropped, and tabs and newlines anywhere.
func parseURL(raw string) (*url.URL, error) {
	raw = strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	raw = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(raw)
	return url.Parse(raw)
}

// parseHTTPURL is an http or https address with a host, normalised as the Rust build's url crate
// does (lower-case scheme and host, no default port, a path of at least /), without its query
// and fragment.
func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := parseURL(raw)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("not an http or https address")
	}
	normalize(u)
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return u, nil
}

// normalize lower-cases the host and drops a default port, as the url crate does.
func normalize(u *url.URL) {
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	if u.Path == "" && u.RawPath == "" {
		u.Path = "/"
	}
}

// urlString is the address as the url crate writes it.
func urlString(u *url.URL) string {
	var b strings.Builder
	b.WriteString(u.Scheme + "://")
	if u.User != nil {
		b.WriteString(u.User.String() + "@")
	}
	b.WriteString(u.Host)
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	b.WriteString(path)
	if u.RawQuery != "" || u.ForceQuery {
		b.WriteString("?" + u.RawQuery)
	}
	if u.Fragment != "" {
		b.WriteString("#" + u.EscapedFragment())
	}
	return b.String()
}

// origin is scheme, host and port, as an error names the place it could not reach.
func origin(u *url.URL) string { return u.Scheme + "://" + u.Host }

// pathBase is the address that segments are added to, each after a /: the url crate pops one
// trailing slash and then writes no / after a bare root.
func pathBase(u *url.URL) string {
	path := u.EscapedPath()
	if len(path) > 1 && strings.HasSuffix(path, "/") {
		path = path[:len(path)-1]
	}
	if path == "/" {
		path = ""
	}
	prefix := u.Scheme + "://"
	if u.User != nil {
		prefix += u.User.String() + "@"
	}
	return prefix + u.Host + path
}

// joinSegments adds segments to a pathBase, skipping . and .. as the url crate does.
func joinSegments(base string, segments ...string) string {
	var b strings.Builder
	b.WriteString(base)
	for _, s := range segments {
		if s == "." || s == ".." {
			continue
		}
		b.WriteString("/" + escapeSegment(s))
	}
	return b.String()
}

// escapeSegment percent-encodes one path segment with the url crate's set for http paths, and
// drops tabs and newlines as it does. It also encodes |, which the url crate leaves: Go's
// net/url takes a path with a bare | as not encoded yet and encodes it anew from its decoded
// form, which would turn an encoded / back into a real one. The server decodes both alike.
func escapeSegment(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\t' || c == '\n' || c == '\r':
		case c < 0x20 || c >= 0x7F || strings.IndexByte(" \"#<>?^`{}/%\\|", c) >= 0:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// encodeQuery writes a query struct as serde_urlencoded does: its fields in order under their
// JSON names, a nil pointer (or an omitempty zero) left out.
func encodeQuery(q any) (string, error) {
	v := reflect.ValueOf(q)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "", nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return "", fmt.Errorf("a query must be a struct, not %s", v.Kind())
	}
	var pairs [][2]string
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fv := v.Field(i)
		if fv.Kind() == reflect.Pointer {
			if fv.IsNil() {
				continue
			}
			fv = fv.Elem()
		} else if strings.Contains(opts, "omitempty") && fv.IsZero() {
			continue
		}
		var s string
		switch fv.Kind() {
		case reflect.String:
			s = fv.String()
		case reflect.Bool:
			s = strconv.FormatBool(fv.Bool())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			s = strconv.FormatInt(fv.Int(), 10)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			s = strconv.FormatUint(fv.Uint(), 10)
		default:
			return "", fmt.Errorf("the query field %s has kind %s", name, fv.Kind())
		}
		pairs = append(pairs, [2]string{name, s})
	}
	return jsonx.EncodeForm(pairs), nil
}

// visibleASCII is what Rust's HeaderValue::from_str takes: visible ASCII, space and tab.
func visibleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '\t' && (c < 0x20 || c >= 0x7F) {
			return false
		}
	}
	return true
}

// headerBytes is what HeaderValue::from_bytes takes: any byte but the controls, tab allowed.
func headerBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '\t' && (c < 0x20 || c == 0x7F) {
			return false
		}
	}
	return true
}

func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > (1<<63-1)-b {
		return 1<<63 - 1
	}
	return a + b
}
