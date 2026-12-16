package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/testkit/golden"
	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/internal/web"
)

// testdata/rust holds what the Rust build (v0.11.1) answered to each request below, read off
// the socket of a server started with router(state) as http/mod.rs builds it: no Google broker,
// no external OAuth, no admin token, public URL http://myllra.test, and a database that cannot
// be reached. Each file is the status line, the headers (lower-case, sorted, without Date) and
// the body (or the length and SHA-256 of a binary one).

const goldenInstallLine = `gh api repos/srcfl/myllra/contents/install.sh -H "Accept: application/vnd.github.raw" | sh`

var goldenRequests = []struct {
	name, method, target string
	body                 []byte
}{
	{"a_get_root", "GET", "/", nil},
	{"a_head_root", "HEAD", "/", nil},
	{"a_get_favicon_svg", "GET", "/favicon.svg", nil},
	{"a_head_favicon_svg", "HEAD", "/favicon.svg", nil},
	{"a_get_favicon_ico", "GET", "/favicon.ico", nil},
	{"a_get_font_geist", "GET", "/fonts/geist.woff2", nil},
	{"a_get_font_mono", "GET", "/fonts/jetbrains-mono.woff2", nil},
	{"a_get_unknown", "GET", "/nothing-here", nil},
	{"a_get_api_unknown", "GET", "/api/v1/nothing-here", nil},
	{"a_delete_me", "DELETE", "/api/v1/me", nil},
	{"a_get_ack", "GET", "/api/v1/ack", nil},
	{"a_head_ack", "HEAD", "/api/v1/ack", nil},
	{"a_post_healthz", "POST", "/healthz", nil},
	{"a_options_channels", "OPTIONS", "/api/v1/channels", nil},
	{"a_get_follow_all", "GET", "/api/v1/me/follow-all", nil},
	{"a_post_skills", "POST", "/api/v1/me/skills/x", nil},
	{"a_foo_me", "FOO", "/api/v1/me", nil},
	{"a_get_in", "GET", "/in/myllra_in_x", nil},
	{"a_get_in_extra", "GET", "/in/myllra_in_x/extra", nil},
	{"a_get_me_slash", "GET", "/api/v1/me/", nil},
	{"a_get_double_slash", "GET", "/api//v1/me", nil},
	{"a_get_empty_param", "GET", "/api/v1/channels//messages", nil},
	{"a_get_encoded_literal", "GET", "/api/v1/m%65", nil},
	{"a_get_dot_segments", "GET", "/api/v1/../v1/me", nil},
	{"a_get_prm", "GET", "/.well-known/oauth-protected-resource", nil},
	{"a_get_prm_mcp", "GET", "/.well-known/oauth-protected-resource/mcp", nil},
	{"a_get_asm", "GET", "/.well-known/oauth-authorization-server", nil},
	{"a_register_ok", "POST", "/oauth/register", []byte("{}")},
	{"a_register_big", "POST", "/oauth/register", bytes.Repeat([]byte("a"), 70*1024)},
	{"a_authorize", "GET", "/oauth/authorize?x=1", nil},
	{"a_callback", "GET", "/oauth/callback", nil},
	{"a_choose", "POST", "/oauth/choose", nil},
	{"a_choose_big", "POST", "/oauth/choose", bytes.Repeat([]byte("a"), 70*1024)},
	{"a_token", "POST", "/oauth/token", nil},
	{"a_me_nokey", "GET", "/api/v1/me", nil},
	{"a_message_abc_nokey", "GET", "/api/v1/messages/abc", nil},
	{"a_post_big_nokey", "POST", "/api/v1/channels/own/messages", bytes.Repeat([]byte("a"), 70*1024)},
	{"a_admin_off", "GET", "/api/v1/admin/persons", nil},
	{"a_get_healthz", "GET", "/healthz", nil},
	{"a_head_healthz", "HEAD", "/healthz", nil},
	{"a_get_message_empty", "GET", "/api/v1/messages/", nil},
	{"a_post_in_empty", "POST", "/in/", nil},
	{"a_get_persons_empty", "GET", "/api/v1/persons//agents", nil},
	{"a_put_members_empty", "PUT", "/api/v1/admin/channels//members/", nil},
	{"a_get_slash_encoded", "GET", "/api/v1/channels/a%2Fb/messages", nil},
	{"a_get_two_segments", "GET", "/api/v1/channels/a/b/messages", nil},
	{"a_post_in_badutf8", "POST", "/in/%FF", nil},
	{"a_post_in_ok", "POST", "/in/myllra_in_x?key=a&key=b", nil},
	{"a_get_root_query", "GET", "/?x=1", nil},
	{"a_get_empty_query", "GET", "/api/v1/me?", nil},
	{"a_get_stream_nokey", "GET", "/api/v1/stream", nil},
	{"a_head_stream_nokey", "HEAD", "/api/v1/stream", nil},
	{"a_get_metrics_off", "GET", "/api/v1/admin/metrics", nil},
	{"a_trace_root", "TRACE", "/", nil},
	{"a_connect_root", "CONNECT", "/", nil},
}

// unreachableDB is a pool whose database is never there: a call that reaches it fails at once.
func unreachableDB(t testing.TB) *db.DB {
	pool, err := pgxpool.New(context.Background(), "postgres://myllra@127.0.0.1:9/myllra_unit_test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &db.DB{Pool: pool}
}

// testSurface is the surface the golden files were made against.
func testSurface(t testing.TB, logs io.Writer) *surface {
	if logs == nil {
		logs = io.Discard
	}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	svc := core.New(core.Deps{DB: unreachableDB(t), Log: log})
	return &surface{
		svc:     svc,
		auth:    auth.New(svc, auth.Config{AuthFailLimit: limits.DefaultAuthFailPerMinute}),
		landing: web.Landing(web.LandingPage{PublicURL: "http://myllra.test", InstallLine: goldenInstallLine}),
		log:     log,
		router:  newRouter(table),
		timeout: RequestTimeout,
	}
}

// serveSurface serves s on a local port for the length of the test.
func serveSurface(t testing.TB, s *surface) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	return srv
}

// rawExchange sends one request as bytes and returns the answer as the golden files hold it.
func rawExchange(t testing.TB, addr, method, target string, body []byte) (string, error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var req bytes.Buffer
	fmt.Fprintf(&req, "%s %s HTTP/1.1\r\nHost: gold.test\r\nConnection: close\r\n", method, target)
	if len(body) > 0 || method == "POST" || method == "PUT" || method == "PATCH" {
		fmt.Fprintf(&req, "Content-Length: %d\r\n", len(body))
	}
	req.WriteString("\r\n")
	req.Write(body)
	if _, err := conn.Write(req.Bytes()); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(conn)
	if err != nil && len(raw) == 0 {
		return "", err
	}
	return normalize(raw, method)
}

// normalize turns a raw answer into the golden form; a chunked body is joined.
func normalize(raw []byte, method string) (string, error) {
	head, rest, found := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !found {
		return "", fmt.Errorf("no end of headers in %q", raw)
	}
	lines := strings.Split(string(head), "\r\n")
	var headers []string
	chunked := false
	for _, l := range lines[1:] {
		k, v, _ := strings.Cut(l, ":")
		k = strings.ToLower(k)
		v = strings.TrimSpace(v)
		if k == "date" {
			continue
		}
		if k == "transfer-encoding" && v == "chunked" {
			chunked = true
		}
		headers = append(headers, k+": "+v)
	}
	sort.Strings(headers)
	body := rest
	if chunked && method != "HEAD" {
		r := bufio.NewReader(bytes.NewReader(rest))
		var joined bytes.Buffer
		for {
			var size int
			line, err := r.ReadString('\n')
			if err != nil {
				return "", err
			}
			if _, err := fmt.Sscanf(strings.TrimSpace(line), "%x", &size); err != nil {
				return "", err
			}
			if size == 0 {
				break
			}
			chunk := make([]byte, size+2)
			if _, err := io.ReadFull(r, chunk); err != nil {
				return "", err
			}
			joined.Write(chunk[:size])
		}
		body = joined.Bytes()
	}
	out := lines[0] + "\n" + strings.Join(headers, "\n") + "\n\n"
	if utf8.Valid(body) {
		return out + string(body), nil
	}
	sum := sha256.Sum256(body)
	return out + fmt.Sprintf("binary %d sha256 %s", len(body), hex.EncodeToString(sum[:])), nil
}

func TestAnswersMatchTheRustBuild(t *testing.T) {
	srv := serveSurface(t, testSurface(t, nil))
	addr := srv.Listener.Addr().String()
	for _, tc := range goldenRequests {
		t.Run(tc.name, func(t *testing.T) {
			want, err := os.ReadFile("testdata/rust/" + tc.name + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			got, err := rawExchange(t, addr, tc.method, tc.target, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			got = withoutHeadersSinceThePort(got)
			wantText := atVersion(string(want), versionsInBody(t, tc.method, tc.target, want))
			// The one difference net/http does not let us remove: it writes its own reason phrase,
			// and for 413 that is not hyper's. No client reads it.
			wantText = strings.Replace(wantText, "HTTP/1.1 413 Payload Too Large\n", "HTTP/1.1 413 Request Entity Too Large\n", 1)
			// A browser may now keep the fonts and icons; the Rust build said no-store.
			if strings.HasPrefix(tc.target, "/fonts/") || strings.HasPrefix(tc.target, "/favicon.") {
				wantText = strings.Replace(wantText, "\ncache-control: no-store\n", "\ncache-control: "+web.AssetCacheControl+"\n", 1)
			}
			if got != wantText {
				t.Fatalf("got\n%s\n\nwant\n%s", clip(got), clip(wantText))
			}
		})
	}
}

// headersSinceThePort are the headers the Go build sends on every answer that the Rust build
// did not; TestEveryAnswerTellsClientsTheirVersion checks them.
var headersSinceThePort = []string{api.ClientLatestHeader, api.ClientMinHeader, api.CanonicalURLHeader}

// withoutHeadersSinceThePort is a golden-form answer without the headersSinceThePort.
func withoutHeadersSinceThePort(answer string) string {
	head, body, ok := strings.Cut(answer, "\n\n")
	if !ok {
		return answer
	}
	var kept []string
	for _, line := range strings.Split(head, "\n") {
		name, _, _ := strings.Cut(line, ":")
		if !slices.Contains(headersSinceThePort, name) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n") + "\n\n" + body
}

// atVersion gives a recorded answer at this build's version (golden.AtVersion), and keeps its
// content-length true when the version changes length. versionsInBody is how often the recorded
// version is in the body the content-length counts; for HEAD that is the GET answer's body, which
// HEAD leaves out.
func atVersion(answer string, versionsInBody int) string {
	head, body, ok := strings.Cut(answer, "\n\n")
	if !ok {
		return golden.AtVersion(answer)
	}
	head, body = golden.AtVersion(head), golden.AtVersion(body)
	if d := versionsInBody * (len(version.Version) - len(golden.RecordedVersion)); d != 0 {
		lines := strings.Split(head, "\n")
		for i, line := range lines {
			if n, found := strings.CutPrefix(line, "content-length: "); found {
				if v, err := strconv.Atoi(n); err == nil {
					lines[i] = "content-length: " + strconv.Itoa(v+d)
				}
			}
		}
		head = strings.Join(lines, "\n")
	}
	return head + "\n\n" + body
}

// versionsInBody counts the recorded version in the body of the answer recorded for method and
// target. A HEAD answer counts the GET answer's body.
func versionsInBody(t *testing.T, method, target string, answer []byte) int {
	t.Helper()
	if method == "HEAD" {
		for _, tc := range goldenRequests {
			if tc.method == "GET" && tc.target == target {
				get, err := os.ReadFile("testdata/rust/" + tc.name + ".txt")
				if err != nil {
					t.Fatal(err)
				}
				answer = get
			}
		}
	}
	_, body, _ := strings.Cut(string(answer), "\n\n")
	return strings.Count(body, golden.RecordedVersion)
}

func clip(s string) string {
	if len(s) > 1500 {
		return s[:1500] + "…"
	}
	return s
}
