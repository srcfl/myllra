package egress

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/version"
)

// outgoing.rs tests::public_and_not.
func TestPublicAndNot(t *testing.T) {
	for _, public := range []string{"1.1.1.1", "8.8.8.8", "100.128.0.1", "2606:4700::1111", "::ffff:1.1.1.1"} {
		if !IsPublic(netip.MustParseAddr(public)) {
			t.Errorf("%s is public", public)
		}
	}
	for _, inner := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1",
		"100.127.255.255", "0.0.0.0", "0.1.2.3", "192.0.0.8", "192.0.2.1", "198.18.0.1",
		"224.0.0.1", "240.0.0.1", "255.255.255.255", "::", "::1", "fc00::1", "fd12::1",
		"fe80::1", "fec0::1", "ff02::1", "2001:db8::1", "64:ff9b::a00:1", "::ffff:10.0.0.1",
		"::ffff:127.0.0.1", "::10.0.0.1",
	} {
		if IsPublic(netip.MustParseAddr(inner)) {
			t.Errorf("%s is not public", inner)
		}
	}
	if IsPublic(netip.MustParseAddr("fe80::1%eth0")) {
		t.Error("a link-local address with a zone is not public")
	}
}

// outgoing.rs tests::addresses_a_webhook_takes.
func TestAddressesAWebhookTakes(t *testing.T) {
	for _, ok := range []string{"https://bots.example.com/myllra?x=1", "https://1.1.1.1/hook"} {
		if _, err := CheckURL(ok, false, Webhook); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, refused := range []string{
		"http://bots.example.com/", "ftp://bots.example.com/", "https://user:pass@bots.example.com/",
		"https://localhost/", "https://api.localhost./", "https://127.0.0.1/", "https://10.0.0.5:8443/",
		"https://[::1]/", "https://[fd00::1]/", "https://169.254.169.254/latest", "not a url", "",
	} {
		if _, err := CheckURL(refused, false, Webhook); err == nil {
			t.Errorf("%s passed", refused)
		}
	}
	long := "https://bots.example.com/" + strings.Repeat("a", MaxURLChars)
	_, err := CheckURL(long, false, Webhook)
	if err == nil || err.Error() != "A webhook address has at most 2000 characters." {
		t.Errorf("a long address: %v", err)
	}
	// Characters, not bytes: 2000 of them that take two bytes each still pass.
	if _, err := CheckURL("https://a.example/"+strings.Repeat("å", MaxURLChars-len("https://a.example/")), false, Webhook); err != nil {
		t.Errorf("2000 characters: %v", err)
	}
	if _, err := CheckURL("ftp://x/", false, Notify); err == nil || err.Error() != "A notify address starts with https://." {
		t.Errorf("what names the address: %v", err)
	}
}

// outgoing.rs tests::local_takes_http_and_this_machine.
func TestLocalTakesHTTPAndThisMachine(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:9000/in", "http://localhost/in"} {
		if _, err := CheckURL(ok, true, Webhook); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, refused := range []string{"ftp://localhost/in", "http://u:p@localhost/in"} {
		if _, err := CheckURL(refused, true, Webhook); err == nil {
			t.Errorf("%s passed", refused)
		}
	}
}

// testdata/check_url.golden is what the Rust build's check_url and is_public answer for each
// input, written by a small program against the url crate the Rust build locks (2.5.9), with
// check_url's body copied from src/server/outgoing.rs. Each line is mode, input, then ok with the
// address as stored and the request target, or err with the text; for mode ip, ok and whether it
// is public. CheckURL must give the same, byte for byte.
func TestCheckURLMatchesTheRustBuild(t *testing.T) {
	f, err := os.Open("testdata/check_url.golden")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines++
		fields := strings.Split(scanner.Text(), "\t")
		unquote := func(s string) string {
			t.Helper()
			out, err := strconv.Unquote(s)
			if err != nil {
				t.Fatalf("line %d: %q: %v", lines, s, err)
			}
			return out
		}
		mode, input := fields[0], unquote(fields[1])
		if mode == "ip" {
			ip, err := netip.ParseAddr(input)
			if fields[2] == "err" {
				if err == nil {
					t.Errorf("%q: netip parses what Rust does not", input)
				}
				continue
			}
			if err != nil {
				t.Errorf("%q: %v", input, err)
				continue
			}
			if got, want := IsPublic(ip), fields[3] == "true"; got != want {
				t.Errorf("IsPublic(%s) = %v, Rust says %v", input, got, want)
			}
			continue
		}
		addr, err := CheckURL(input, mode == "local", Webhook)
		switch fields[2] {
		case "ok":
			if err != nil {
				t.Errorf("%s %q: %v; Rust takes it as %s", mode, input, err, fields[3])
				continue
			}
			if got, want := addr.String(), unquote(fields[3]); got != want {
				t.Errorf("%s %q: written %q, Rust writes %q", mode, input, got, want)
			}
			if got, want := addr.path+addr.query, unquote(fields[4]); got != want {
				t.Errorf("%s %q: target %q, Rust's is %q", mode, input, got, want)
			}
		case "err":
			want := unquote(fields[3])
			if err == nil {
				t.Errorf("%s %q: took it as %s; Rust says %q", mode, input, addr, want)
			} else if err.Error() != want {
				t.Errorf("%s %q: %q, Rust says %q", mode, input, err.Error(), want)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if lines < 200 {
		t.Fatalf("read %d lines of the golden file", lines)
	}
}

func TestAnAddressStaysOutOfTheLog(t *testing.T) {
	addr, err := CheckURL("https://example.com/in?token=abc", false, Webhook)
	if err != nil {
		t.Fatal(err)
	}
	if got := addr.LogValue().String(); strings.Contains(got, "abc") || strings.Contains(got, "example") {
		t.Errorf("LogValue shows %q", got)
	}
}

// received is what a test receiver saw of one request.
type received struct {
	target string
	header http.Header
	body   string
}

func receiver(t *testing.T, status int) (*httptest.Server, <-chan received) {
	t.Helper()
	got := make(chan received, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- received{target: r.RequestURI, header: r.Header.Clone(), body: string(body)}
		if status == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

// rawReceiver reads one request off the wire as it came, since net/http's server refuses a
// request target such as /%zz that the URL Standard leaves alone.
func rawReceiver(t *testing.T) (string, <-chan received) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got := make(chan received, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		line, _ := r.ReadString('\n')
		parts := strings.Fields(line)
		header := http.Header{}
		length := 0
		for {
			h, _ := r.ReadString('\n')
			h = strings.TrimRight(h, "\r\n")
			if h == "" {
				break
			}
			name, value, _ := strings.Cut(h, ":")
			header.Add(name, strings.TrimSpace(value))
			if strings.EqualFold(name, "Content-Length") {
				length, _ = strconv.Atoi(strings.TrimSpace(value))
			}
		}
		body := make([]byte, length)
		_, _ = io.ReadFull(r, body)
		_, _ = conn.Write([]byte("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"))
		if len(parts) > 1 {
			got <- received{target: parts[1], header: header, body: string(body)}
		}
	}()
	return "http://" + l.Addr().String(), got
}

func TestTheClientSendsWhatReqwestSent(t *testing.T) {
	base, got := rawReceiver(t)
	client, err := NewClient(true)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := CheckURL(base+"/in/a|b[c]/%zz?x=`{}|", true, Webhook)
	if err != nil {
		t.Fatal(err)
	}
	req, err := addr.NewRequest(context.Background(), http.MethodPost, strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d", resp.StatusCode)
	}
	r := <-got
	// The path and query as the URL Standard writes them, which net/url would have escaped.
	if r.target != "/in/a|b[c]/%zz?x=`{}|" {
		t.Errorf("request target %q", r.target)
	}
	if r.header.Get("Accept") != "*/*" || r.header.Get("User-Agent") != "myllra/"+version.Version {
		t.Errorf("headers %v", r.header)
	}
	if r.header.Get("Accept-Encoding") != "" {
		t.Errorf("Accept-Encoding %q: reqwest asked for no compression", r.header.Get("Accept-Encoding"))
	}
	if r.body != `{"a":1}` {
		t.Errorf("body %q", r.body)
	}
}

func TestTheClientFollowsNoRedirect(t *testing.T) {
	srv, got := receiver(t, http.StatusFound)
	client, _ := NewClient(true)
	resp, err := client.Post(srv.URL+"/in", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status %d; a redirect is the answer", resp.StatusCode)
	}
	<-got
	select {
	case r := <-got:
		t.Errorf("followed the redirect to %s", r.target)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTheClientRefusesAnAddressThatIsNotPublic(t *testing.T) {
	srv, got := receiver(t, http.StatusOK)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	client, _ := NewClient(false)
	for _, target := range []string{"http://localhost:" + port + "/in", srv.URL + "/in"} {
		_, err := client.Post(target, "application/json", strings.NewReader("{}"))
		if err == nil {
			t.Fatalf("%s: posted", target)
		}
		if got := Reason(err); got != "the host has no public address" {
			t.Errorf("%s: reason %q (%v)", target, got, err)
		}
	}
	select {
	case <-got:
		t.Error("the receiver on this machine got a post")
	default:
	}
}

func TestReasons(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	client := newClient(true, 100*time.Millisecond, ConnectTimeout)
	_, err := client.Get(slow.URL)
	if got := Reason(err); got != "no answer within 10 s" {
		t.Errorf("a slow answer: %q (%v)", got, err)
	}

	// A port nothing listens on.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()
	_, err = newClient(true, time.Second, time.Second).Get("http://" + closed + "/")
	if got := Reason(err); got != "could not connect" {
		t.Errorf("a refused connection: %q (%v)", got, err)
	}

	// A server that hangs up without an answer.
	hangup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer hangup.Close()
	_, err = newClient(true, time.Second, time.Second).Get(hangup.URL)
	if got := Reason(err); got != "could not post" {
		t.Errorf("a hang-up: %q (%v)", got, err)
	}

	if got := Reason(&connectError{errors.New("tls: bad certificate")}); got != "could not connect" {
		t.Errorf("a TLS failure: %q", got)
	}
}

// A host's address that never answers leaves time for the next one, every address has its try, and
// none gets longer than is left.
func TestADeadAddressLeavesTimeForTheNext(t *testing.T) {
	dead, live := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	connect := func(ctx context.Context, ip netip.Addr) (net.Conn, error) {
		if ip == live {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			conn, other := net.Pipe()
			_ = other.Close()
			return conn, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
		defer cancel()
		started := time.Now()
		conn, err := firstToAnswer(ctx, []netip.Addr{dead, live}, connect)
		if err != nil {
			t.Fatalf("the live address got no try: %v", err)
		}
		_ = conn.Close()
		if took := time.Since(started); took != ConnectTimeout/2 {
			t.Errorf("the dead address took %v of %v", took, ConnectTimeout)
		}

		// An address gets leastTry even when its share is less, and the whole stays in its time.
		started = time.Now()
		ctx, cancel = context.WithTimeout(context.Background(), ConnectTimeout)
		defer cancel()
		var tries []time.Duration
		_, err = firstToAnswer(ctx, []netip.Addr{dead, dead, dead, dead}, func(ctx context.Context, ip netip.Addr) (net.Conn, error) {
			at := time.Now()
			defer func() { tries = append(tries, time.Since(at)) }()
			return connect(ctx, ip)
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != ConnectTimeout {
			t.Errorf("%v after %v", err, time.Since(started))
		}
		if want := []time.Duration{leastTry, leastTry, time.Second}; !slices.Equal(tries, want) {
			t.Errorf("the tries took %v, not %v", tries, want)
		}
	})
}
