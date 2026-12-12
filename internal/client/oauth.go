package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unsafe"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/htmlx"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// Browser OAuth 2.1 PKCE login (myllra login --oauth) with RFC 8414 metadata discovery, RFC 7591
// dynamic client registration, and either a local loopback callback listener or a hosted
// remote/SSH copy-code callback.

const (
	oauthTimeout      = 15 * time.Second
	callbackTimeout   = 300 * time.Second
	socketReadTimeout = 5 * time.Second
	maxCallbackBytes  = 8192
	oauthScopes       = "read write hooks channels"
)

// LoginMode is how myllra login --oauth gets the code back.
type LoginMode int

const (
	LoginAuto LoginMode = iota
	LoginLocal
	LoginRemote
)

// OAuthTokens is what a sign-in gives. Never log it.
type OAuthTokens struct {
	AccessToken  string
	RefreshToken *string
	// ClientID is the client this login registered; a refresh must name the same one.
	ClientID string
	// TokenEndpoint is where a refresh goes.
	TokenEndpoint string
	// ExpiresAt is when the access token stops working, in seconds since 1970, when the server
	// said.
	ExpiresAt *int64
}

// AgentKey is the config file entry for these tokens: the access token as the key, and what it
// takes to renew it when the server gave a refresh token.
func (t *OAuthTokens) AgentKey() AgentKey {
	entry := AgentKey{Key: t.AccessToken}
	if t.RefreshToken != nil {
		refresh, client, endpoint := *t.RefreshToken, t.ClientID, t.TokenEndpoint
		entry.RefreshToken, entry.ClientID, entry.TokenEndpoint = &refresh, &client, &endpoint
	}
	entry.ExpiresAt = t.ExpiresAt
	return entry
}

// String keeps the tokens out of anything printed.
func (t *OAuthTokens) String() string { return "OAuthTokens{…}" }

// LogValue keeps the tokens out of the logs.
func (t *OAuthTokens) LogValue() slog.Value { return slog.StringValue(t.String()) }

type authServerMetadata struct {
	AuthorizationEndpoint         *string  `json:"authorization_endpoint"`
	TokenEndpoint                 *string  `json:"token_endpoint"`
	RegistrationEndpoint          *string  `json:"registration_endpoint"`
	CLICallbackEndpoint           *string  `json:"cli_callback_endpoint"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
}

type registerClientRequest struct {
	ClientName              string    `json:"client_name"`
	RedirectURIs            [1]string `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	GrantTypes              [2]string `json:"grant_types"`
	ResponseTypes           [1]string `json:"response_types"`
}

// OAuthLogin signs in through the server's broker in the browser and returns the issued tokens.
// agent (from --agent or MYLLRA_AGENT) asks the server for that one of the person's agents;
// without it a person with several agents picks one in the browser. It talks on r's standard
// streams and reads SSH_* from r.Env.
func OAuthLogin(ctx context.Context, r *cmdenv.Run, serverURL string, mode LoginMode, agent *string) (*OAuthTokens, error) {
	base, err := parseHTTPURL(strings.TrimSpace(serverURL))
	if err != nil {
		return nil, failf("%s is not an http or https address", rustcompat.Debug(render.CleanLine(serverURL)))
	}
	meta, err := fetchMetadata(ctx, base)
	if err != nil {
		return nil, err
	}
	if meta.RegistrationEndpoint == nil {
		return nil, failf("OAuth server metadata is missing registration_endpoint; use --key instead")
	}
	if len(meta.CodeChallengeMethodsSupported) > 0 && !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") {
		return nil, failf("OAuth server does not support PKCE S256")
	}

	lines := newLineSource(r.Stdin)
	defer lines.close()
	tty := IsTerminal(r.Stdin)
	remote, err := chooseLoginMode(ctx, r, lines, mode, tty, isSSH(r.Env))
	if err != nil {
		return nil, err
	}

	verifier := randomBase64URL(48)
	challenge := s256Challenge(verifier)
	state := randomBase64URL(24)
	resource := strings.TrimRight(urlString(base), "/")
	authorize := func(clientID, redirectURI string) (string, error) {
		u, err := buildAuthorizeURL(*meta.AuthorizationEndpoint, clientID, redirectURI, challenge, state, resource, agent)
		if err != nil {
			return "", err
		}
		return urlString(u), nil
	}

	var redirectURI, clientID, code string
	if remote && meta.CLICallbackEndpoint != nil {
		redirectURI = *meta.CLICallbackEndpoint
		if _, err := parseEndpointURL(redirectURI, "cli_callback_endpoint"); err != nil {
			return nil, err
		}
		if clientID, err = registerClient(ctx, *meta.RegistrationEndpoint, redirectURI); err != nil {
			return nil, err
		}
		authURL, err := authorize(clientID, redirectURI)
		if err != nil {
			return nil, err
		}
		r.Note("Open this URL in your browser (on any device) to sign in:")
		r.Note(authURL)
		r.Note("After approving, copy the one-time code (or full redirect URL) and paste it here, then press Enter:")
		if code, err = readPastedCode(ctx, lines, state, callbackTimeout); err != nil {
			return nil, err
		}
	} else {
		listener, uri, err := bindLoopbackListener()
		if err != nil {
			return nil, err
		}
		defer listener.Close()
		redirectURI = uri
		if clientID, err = registerClient(ctx, *meta.RegistrationEndpoint, redirectURI); err != nil {
			return nil, err
		}
		authURL, err := authorize(clientID, redirectURI)
		if err != nil {
			return nil, err
		}
		r.Note("Open this URL in your browser to sign in:")
		r.Note(authURL)
		switch {
		case !remote:
			openBrowser(authURL)
		case tty:
			r.Note("If your browser is on another machine, paste the failed callback URL here and press Enter:")
		}
		if code, err = waitForLocalOrPasted(ctx, listener, lines, state, callbackTimeout, tty); err != nil {
			return nil, err
		}
	}

	tokens, fail := tokenRequest(ctx, *meta.TokenEndpoint, clientID, [][2]string{
		{"grant_type", "authorization_code"},
		{"code", code},
		{"redirect_uri", redirectURI},
		{"client_id", clientID},
		{"code_verifier", verifier},
	}, "exchange")
	if fail != nil {
		return nil, &cmdenv.Fail{Message: fail.message}
	}
	return tokens, nil
}

func bindLoopbackListener() (*net.TCPListener, string, error) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, "", failf("could not bind local OAuth callback listener: %s", rustcompat.IOError(err))
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return listener, fmt.Sprintf("http://127.0.0.1:%d/callback", port), nil
}

func isSSH(env cmdenv.Env) bool {
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if v, ok := env(name); ok && v != "" {
			return true
		}
	}
	return false
}

// parseModeChoice reads the answer to the mode question: true for remote.
func parseModeChoice(input string, defaultRemote bool) (remote, ok bool) {
	switch asciiLower(strings.TrimSpace(input)) {
	case "":
		return defaultRemote, true
	case "1", "local", "l":
		return false, true
	case "2", "remote", "r", "ssh":
		return true, true
	}
	return false, false
}

func chooseLoginMode(ctx context.Context, r *cmdenv.Run, lines *lineSource, mode LoginMode, tty, ssh bool) (bool, error) {
	switch {
	case mode == LoginRemote:
		return true, nil
	case mode == LoginLocal:
		return false, nil
	case !tty:
		return ssh, nil
	}
	localTag, remoteTag, def := " [default]", "", "1"
	if ssh {
		localTag, remoteTag, def = "", " [default]", "2"
	}
	r.Note("How would you like to sign in?")
	r.Note("  1) Local browser (automatic callback on 127.0.0.1)" + localTag)
	r.Note("  2) Remote / SSH (open link on another device and paste code back here)" + remoteTag)
	for {
		fmt.Fprintf(r.Stderr, "Choose [1/2] (Enter for %s): ", def)
		line, err := lines.next(ctx, time.Time{})
		switch {
		case errors.Is(err, io.EOF):
			return false, failf("OAuth sign-in cancelled")
		case ctx.Err() != nil:
			return false, ctx.Err()
		case err != nil:
			return false, failf("could not read login mode choice: %s", rustcompat.IOError(err))
		}
		if remote, ok := parseModeChoice(line, ssh); ok {
			return remote, nil
		}
		r.Note("Please enter 1 or 2.")
	}
}

// oauthDo sends one request of the sign-in, with its own 15-second limit. sent is false when
// no answer came, so the caller can word the error as the Rust build did.
func oauthDo(ctx context.Context, method, target string, body []byte, contentType string) (status int, answer []byte, sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, oauthTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "*/*")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := sharedHTTP().Do(req)
	if err != nil {
		return 0, nil, false, err
	}
	defer resp.Body.Close()
	answer, err = io.ReadAll(resp.Body)
	return resp.StatusCode, answer, true, err
}

// sendFailed is reqwest's words for a request that got no answer.
func sendFailed(target string) string { return "error sending request for url (" + target + ")" }

// The words reqwest used for a body that broke off, and for one that is not the JSON wanted.
const (
	bodyFailed   = "request or response body error"
	decodeFailed = "error decoding response body"
)

func success(status int) bool { return status >= 200 && status <= 299 }

func fetchMetadata(ctx context.Context, base *url.URL) (*authServerMetadata, error) {
	target := joinSegments(pathBase(base), ".well-known", "oauth-authorization-server")
	status, body, sent, err := oauthDo(ctx, http.MethodGet, target, nil, "")
	if !sent {
		return nil, failf("could not reach %s for OAuth metadata: %s", origin(base), render.CleanLine(sendFailed(target)))
	}
	if !success(status) {
		return nil, failf("OAuth login is not enabled on %s (metadata endpoint returned %d); pass --key or pipe a key instead",
			render.CleanLine(strings.TrimRight(urlString(base), "/")), status)
	}
	if err != nil {
		return nil, failf("OAuth authorization server metadata is invalid JSON: %s", bodyFailed)
	}
	var meta authServerMetadata
	if json.Unmarshal(body, &meta) != nil || meta.AuthorizationEndpoint == nil || meta.TokenEndpoint == nil {
		return nil, failf("OAuth authorization server metadata is invalid JSON: %s", decodeFailed)
	}
	return &meta, nil
}

func registerClient(ctx context.Context, registrationEndpoint, redirectURI string) (string, error) {
	u, err := parseEndpointURL(registrationEndpoint, "registration_endpoint")
	if err != nil {
		return "", err
	}
	body := jsonx.MustMarshal(registerClientRequest{
		ClientName:              "myllra-cli",
		RedirectURIs:            [1]string{redirectURI},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              [2]string{"authorization_code", "refresh_token"},
		ResponseTypes:           [1]string{"code"},
	})
	target := urlString(u)
	status, answer, sent, err := oauthDo(ctx, http.MethodPost, target, body, "application/json")
	if !sent {
		return "", failf("OAuth client registration failed: %s", sendFailed(target))
	}
	if !success(status) {
		return "", failf("OAuth client registration failed with HTTP %d", status)
	}
	if err != nil {
		return "", failf("invalid OAuth registration response: %s", bodyFailed)
	}
	var parsed struct {
		ClientID *string `json:"client_id"`
	}
	if json.Unmarshal(answer, &parsed) != nil || parsed.ClientID == nil {
		return "", failf("invalid OAuth registration response: %s", decodeFailed)
	}
	if strings.TrimSpace(*parsed.ClientID) == "" {
		return "", failf("OAuth registration returned an empty client_id")
	}
	return *parsed.ClientID, nil
}

// parseEndpointURL is an http or https address the OAuth server gave.
func parseEndpointURL(raw, name string) (*url.URL, error) {
	u, err := parseURL(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, failf("OAuth server returned an invalid %s: %s", name, rustcompat.Debug(render.CleanLine(raw)))
	}
	normalize(u)
	return u, nil
}

func buildAuthorizeURL(endpoint, clientID, redirectURI, challenge, state, resource string, agent *string) (*url.URL, error) {
	u, err := parseEndpointURL(endpoint, "authorization_endpoint")
	if err != nil {
		return nil, err
	}
	pairs := [][2]string{
		{"response_type", "code"},
		{"client_id", clientID},
		{"redirect_uri", redirectURI},
		{"code_challenge", challenge},
		{"code_challenge_method", "S256"},
		{"state", state},
		{"scope", oauthScopes},
		{"resource", resource},
	}
	if agent != nil {
		pairs = append(pairs, [2]string{"requested_agent", *agent})
	}
	query := jsonx.EncodeForm(pairs)
	if u.RawQuery != "" {
		query = u.RawQuery + "&" + query
	}
	u.RawQuery, u.ForceQuery = query, false
	return u, nil
}

// tokenFailure is why a call to the token endpoint failed. refused is the server saying no to
// the grant itself (HTTP 400 or 401: the refresh token is unknown, used, revoked or expired), as
// opposed to a network problem or a server error, where the same refresh token may well still
// work.
type tokenFailure struct {
	message string
	refused bool
}

func tokenRequest(ctx context.Context, tokenEndpoint, clientID string, params [][2]string, what string) (*OAuthTokens, *tokenFailure) {
	u, err := parseEndpointURL(tokenEndpoint, "token_endpoint")
	if err != nil {
		return nil, &tokenFailure{message: failMessage(err)}
	}
	target := urlString(u)
	status, answer, sent, err := oauthDo(ctx, http.MethodPost, target, []byte(jsonx.EncodeForm(params)), "application/x-www-form-urlencoded")
	if !sent {
		return nil, &tokenFailure{message: fmt.Sprintf("OAuth token %s failed: %s", what, sendFailed(target))}
	}
	if !success(status) {
		return nil, &tokenFailure{
			message: fmt.Sprintf("OAuth token %s failed with HTTP %d", what, status),
			refused: status == 400 || status == 401,
		}
	}
	if err != nil {
		return nil, &tokenFailure{message: "invalid OAuth token response: " + bodyFailed}
	}
	var parsed struct {
		AccessToken  *string `json:"access_token"`
		RefreshToken *string `json:"refresh_token"`
		// ExpiresIn is how many seconds the access token lives.
		ExpiresIn *int64 `json:"expires_in"`
	}
	if json.Unmarshal(answer, &parsed) != nil || parsed.AccessToken == nil {
		return nil, &tokenFailure{message: "invalid OAuth token response: " + decodeFailed}
	}
	if strings.TrimSpace(*parsed.AccessToken) == "" {
		return nil, &tokenFailure{message: "OAuth token endpoint returned an empty access_token"}
	}
	if !visibleASCII(*parsed.AccessToken) || strings.ContainsAny(*parsed.AccessToken, " \t") {
		return nil, &tokenFailure{message: "OAuth token endpoint returned an invalid access_token"}
	}
	tokens := &OAuthTokens{AccessToken: *parsed.AccessToken, ClientID: clientID, TokenEndpoint: tokenEndpoint}
	if parsed.RefreshToken != nil && strings.TrimSpace(*parsed.RefreshToken) != "" {
		tokens.RefreshToken = parsed.RefreshToken
	}
	if parsed.ExpiresIn != nil && *parsed.ExpiresIn > 0 {
		at := saturatingAdd(UnixNow(), *parsed.ExpiresIn)
		tokens.ExpiresAt = &at
	}
	return tokens, nil
}

// refreshGrant trades refreshToken for a new access token and a new refresh token (the server
// rotates them: the old refresh token stops working, and using it again revokes the whole
// sign-in).
func refreshGrant(ctx context.Context, tokenEndpoint, clientID, refreshToken string) (*OAuthTokens, *tokenFailure) {
	tokens, fail := tokenRequest(ctx, tokenEndpoint, clientID, [][2]string{
		{"grant_type", "refresh_token"},
		{"refresh_token", refreshToken},
		{"client_id", clientID},
	}, "refresh")
	if fail != nil {
		return nil, fail
	}
	// A server that does not rotate keeps the old refresh token valid.
	if tokens.RefreshToken == nil {
		tokens.RefreshToken = &refreshToken
	}
	return tokens, nil
}

func randomBase64URL(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf) // never fails: Go's crypto/rand ends the process instead
	return base64.RawURLEncoding.EncodeToString(buf)
}

func s256Challenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// openBrowser opens url in the system's browser, if the system has a way.
var openBrowser = func(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	default:
		return
	}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// IsTerminal reports whether r is a terminal, as Rust's is_terminal does (a tcgetattr that
// works; /dev/null is a character device but no terminal).
func IsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	var request uintptr = 0x5401 // TCGETS on Linux
	if runtime.GOOS == "darwin" {
		request = 0x40487413 // TIOCGETA
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var t syscall.Termios
	errno := syscall.EBADF
	_ = raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(unsafe.Pointer(&t)))
	})
	return errno == 0
}

// ---- the code coming back ----

type callbackKind int

const (
	callbackOAuth callbackKind = iota
	callbackStateMismatch
	callbackMissingCode
)

type callbackError struct {
	kind   callbackKind
	detail string
}

func (e *callbackError) htmlDetail() string {
	switch e.kind {
	case callbackStateMismatch:
		return "OAuth state mismatch. Please retry from your terminal."
	case callbackMissingCode:
		return "Missing authorization code in callback."
	}
	return e.detail
}

func (e *callbackError) fail() error {
	switch e.kind {
	case callbackStateMismatch:
		return failf("OAuth state mismatch; please retry login")
	case callbackMissingCode:
		return failf("OAuth callback did not include an authorization code")
	}
	return failf("OAuth sign-in failed: %s", render.CleanLine(e.detail))
}

func sameState(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func extractCallbackParams(rawQuery, expectedState string) (string, *callbackError) {
	var code, state, oauthErr, description *string
	for _, p := range jsonx.ParseForm(rawQuery) {
		value := p[1]
		switch p[0] {
		case "code":
			code = &value
		case "state":
			state = &value
		case "error":
			oauthErr = &value
		case "error_description":
			description = &value
		}
	}
	if oauthErr != nil {
		detail := *oauthErr
		if description != nil && *description != "" {
			detail = *description
		}
		return "", &callbackError{kind: callbackOAuth, detail: detail}
	}
	if state == nil || !sameState(*state, expectedState) {
		return "", &callbackError{kind: callbackStateMismatch}
	}
	if code == nil || *code == "" {
		return "", &callbackError{kind: callbackMissingCode}
	}
	return *code, nil
}

// parsePastedCallback reads what the user pasted: the full callback URL, code#state, or the
// code alone.
func parsePastedCallback(raw, expectedState string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", failf("empty sign-in code")
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		u, err := parseURL(trimmed)
		if err != nil || u.Hostname() == "" {
			return "", failf("invalid callback URL pasted")
		}
		code, cerr := extractCallbackParams(u.RawQuery, expectedState)
		if cerr != nil {
			return "", cerr.fail()
		}
		return code, nil
	}
	if code, state, ok := strings.Cut(trimmed, "#"); ok {
		code, state = strings.TrimSpace(code), strings.TrimSpace(state)
		if code == "" || strings.ContainsFunc(code, unicode.IsSpace) {
			return "", failf("invalid sign-in code format")
		}
		if !sameState(state, expectedState) {
			return "", failf("OAuth state mismatch; please retry login")
		}
		return code, nil
	}
	if strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsSpace(r) || r == '?' || r == '&' || r == '/'
	}) {
		return "", failf("invalid sign-in code; paste the code or full callback URL")
	}
	return trimmed, nil
}

func readPastedCode(ctx context.Context, lines *lineSource, expectedState string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		line, err := lines.next(ctx, deadline)
		switch {
		case errors.Is(err, errLineTimeout):
			return "", failf("timed out waiting for pasted OAuth code")
		case errors.Is(err, io.EOF):
			return "", failf("stdin closed before an OAuth code was pasted")
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil:
			return "", failf("could not read pasted OAuth code: %s", rustcompat.IOError(err))
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		return parsePastedCallback(line, expectedState)
	}
}

// waitForLocalOrPasted takes the code from the browser's callback, or at a terminal also from a
// pasted line, whichever comes first.
func waitForLocalOrPasted(ctx context.Context, listener *net.TCPListener, lines *lineSource, expectedState string, timeout time.Duration, tty bool) (string, error) {
	if !tty {
		return waitForCallback(ctx, listener, expectedState, timeout)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		code string
		err  error
	}
	results := make(chan result, 2)
	go func() {
		code, err := waitForCallback(ctx, listener, expectedState, timeout)
		results <- result{code, err}
	}()
	go func() {
		code, err := readPastedCode(ctx, lines, expectedState, timeout)
		results <- result{code, err}
	}()
	first := <-results
	return first.code, first.err
}

func waitForCallback(ctx context.Context, listener *net.TCPListener, expectedState string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	stop := context.AfterFunc(ctx, func() { _ = listener.SetDeadline(time.Now()) })
	defer stop()
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		_ = listener.SetDeadline(deadline)
		conn, err := listener.Accept()
		if err != nil {
			switch {
			case ctx.Err() != nil:
				return "", ctx.Err()
			case isTimeout(err):
				return "", failf("timed out waiting for browser OAuth callback")
			}
			return "", failf("OAuth callback accept failed: %s", rustcompat.IOError(err))
		}
		code, done, err := answerCallback(conn, expectedState)
		conn.Close()
		if done {
			return code, err
		}
	}
}

// answerCallback reads one request to the loopback listener and answers it. done is false for
// a request that was not the callback (a favicon, a stray connection).
func answerCallback(conn net.Conn, expectedState string) (code string, done bool, err error) {
	raw, err := readHTTPRequest(conn)
	if err != nil {
		return "", false, nil
	}
	method, target, ok := parseRequestLine(raw)
	if !ok {
		writeHTTPResponse(conn, 400, "Bad Request", htmlPage("Bad Request", "Malformed OAuth callback request."))
		return "", false, nil
	}
	if method != "GET" {
		writeHTTPResponse(conn, 405, "Method Not Allowed", htmlPage("Method Not Allowed", "Expected GET callback."))
		return "", false, nil
	}
	u, err := parseURL("http://127.0.0.1" + target)
	if err != nil {
		writeHTTPResponse(conn, 400, "Bad Request", htmlPage("Bad Request", "Invalid callback URL."))
		return "", false, nil
	}
	if u.EscapedPath() != "/callback" {
		writeHTTPResponse(conn, 404, "Not Found", htmlPage("Not Found", "Waiting for /callback."))
		return "", false, nil
	}
	code, cerr := extractCallbackParams(u.RawQuery, expectedState)
	if cerr != nil {
		writeHTTPResponse(conn, 400, "Bad Request", htmlPage("Myllra sign-in failed", cerr.htmlDetail()))
		return "", true, cerr.fail()
	}
	writeHTTPResponse(conn, 200, "OK", htmlPage("Signed in to Myllra",
		"Authentication succeeded. You may close this tab and return to your terminal."))
	return code, true, nil
}

func readHTTPRequest(conn net.Conn) (string, error) {
	_ = conn.SetReadDeadline(time.Now().Add(socketReadTimeout))
	buf := make([]byte, 0, 1024)
	chunk := make([]byte, 1024)
	for {
		n, err := conn.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if bytes.Contains(buf, []byte("\r\n\r\n")) || bytes.Contains(buf, []byte("\n\n")) || len(buf) >= maxCallbackBytes {
			break
		}
	}
	return rustcompat.Lossy(buf), nil
}

func parseRequestLine(raw string) (method, target string, ok bool) {
	lines := rustLines(raw)
	if len(lines) == 0 {
		return "", "", false
	}
	parts := strings.Fields(lines[0])
	if len(parts) < 2 || !strings.HasPrefix(parts[1], "/") {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func writeHTTPResponse(conn net.Conn, status int, reason, body string) {
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: text/html; charset=utf-8\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		status, reason, len(body))
	_, _ = io.WriteString(conn, head+body)
}

func htmlPage(title, body string) string {
	title, body = htmlx.Escape(title), htmlx.Escape(body)
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>` + title + `</title>` +
		`<style>body{font-family:system-ui,-apple-system,sans-serif;max-width:34rem;margin:4rem auto;padding:0 1.5rem;line-height:1.5;color:#111}` +
		`h1{font-size:1.25rem;margin-bottom:.5rem}</style></head>` +
		`<body><h1>` + title + `</h1><p>` + body + `</p></body></html>`
}

// ---- lines from standard input ----

var errLineTimeout = errors.New("timed out")

// lineSource hands out lines of standard input one at a time, so a read can give up at a
// deadline or when ctx ends (a read of a file in Go cannot be interrupted).
type lineSource struct {
	r     io.Reader
	once  sync.Once
	lines chan lineResult
	done  chan struct{}
	quit  sync.Once
}

type lineResult struct {
	text string
	err  error
}

func newLineSource(r io.Reader) *lineSource {
	if r == nil {
		r = strings.NewReader("")
	}
	return &lineSource{r: r, lines: make(chan lineResult), done: make(chan struct{})}
}

func (s *lineSource) start() {
	s.once.Do(func() {
		go func() {
			defer close(s.lines)
			br := bufio.NewReader(s.r)
			for {
				line, err := br.ReadString('\n')
				if line != "" && !s.send(lineResult{text: line}) {
					return
				}
				if err != nil {
					s.send(lineResult{err: err})
					return
				}
			}
		}()
	})
}

func (s *lineSource) send(l lineResult) bool {
	select {
	case s.lines <- l:
		return true
	case <-s.done:
		return false
	}
}

func (s *lineSource) close() { s.quit.Do(func() { close(s.done) }) }

// next is the next line with its newline, io.EOF when the input has ended, errLineTimeout at
// the deadline (zero: none) and ctx.Err() when ctx ends.
func (s *lineSource) next(ctx context.Context, deadline time.Time) (string, error) {
	s.start()
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		t := time.NewTimer(time.Until(deadline))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case l, ok := <-s.lines:
		if !ok {
			return "", io.EOF
		}
		return l.text, l.err
	case <-timeout:
		return "", errLineTimeout
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
