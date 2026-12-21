package testkit

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/server"
)

// The server under test as a child process: MYLLRA_TEST_BIN serve, set up through the
// environment that SPEC.md, "Config", describes, so the tests check another build of myllra
// from the outside (tests/common/external.rs). The child gets an empty environment but for
// PATH, HOME and its config, and what it prints goes to the server's log, which a failing test
// shows.

const (
	// readyLimit is how long a new server may take before /healthz answers.
	readyLimit = 20 * time.Second
	// stopLimit is how long a server may take to exit after SIGTERM. SPEC.md promises 10 seconds.
	stopLimit = 15 * time.Second
	// poll is how often to look at a starting or stopping server.
	poll = 25 * time.Millisecond
	// portTries is how many free ports to try when another process takes the one picked first.
	portTries = 5
)

// child is a myllra serve this test started.
type child struct {
	bin    string
	cmd    *exec.Cmd
	exited chan struct{}
	log    *testLog
	// from is where in the log this start's output begins; a restart adds to the same log.
	from int
}

// errPortTaken is a child that could not listen, because something else holds the port.
var errPortTaken = errors.New("another process holds the port")

// startChild starts bin serve with cfg, and waits until it answers. Port 0 in cfg.Bind becomes
// a free port, which is written back, so a restart comes back on the same one.
func startChild(t testing.TB, bin string, cfg *server.Config, log *testLog) *child {
	t.Helper()
	pickPort := cfg.Bind.Port() == 0
	for tries := 1; ; tries++ {
		if pickPort {
			cfg.Bind = netip.AddrPortFrom(cfg.Bind.Addr(), freePort(t, cfg.Bind.Addr()))
		}
		c, err := tryChild(t, bin, *cfg, log)
		switch {
		case err == nil:
			return c
		case errors.Is(err, errPortTaken) && pickPort && tries < portTries:
			continue
		case errors.Is(err, errPortTaken):
			t.Fatalf("%s serve could not listen on %s: %v", bin, cfg.Bind, err)
		default:
			t.Fatalf("%s serve did not start: %v", bin, err)
		}
	}
}

func tryChild(t testing.TB, bin string, cfg server.Config, log *testLog) (*child, error) {
	t.Helper()
	cmd := exec.Command(bin, "serve")
	for _, name := range []string{"PATH", "HOME"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	for _, kv := range environment(t, cfg) {
		cmd.Env = append(cmd.Env, kv[0]+"="+kv[1])
	}
	cmd.Stdout, cmd.Stderr = log, log
	c := &child{bin: bin, cmd: cmd, exited: make(chan struct{}), log: log, from: log.len()}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cannot start %s: %v", bin, err)
	}
	go func() {
		_ = cmd.Wait()
		close(c.exited)
	}()

	probe := probeURL(cfg)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the tests' own certificates
	}}
	defer client.CloseIdleConnections()
	end := time.Now().Add(readyLimit)
	for {
		select {
		case <-c.exited:
			output := log.since(c.from)
			if strings.Contains(strings.ToLower(output), "address already in use") {
				return nil, errPortTaken
			}
			return nil, fmt.Errorf("it exited (%s) and wrote:\n%s", cmd.ProcessState, output)
		default:
		}
		// Any answer will do: the tests themselves judge what it says. It must come from this
		// child, though: between freePort and the child's bind, another process may have taken
		// the port, and then the child fails to bind but the probe gets an answer.
		if res, err := client.Get(probe); err == nil {
			_ = res.Body.Close()
			switch pid := holder(cmd.Process.Pid, cfg.Bind.Port()); {
			case pid == cmd.Process.Pid:
				return c, nil
			case pid > 0:
				// A wrapper that started the server as its own child. Signals to the wrapper
				// would not reach the server, so it cannot be stopped as a deploy stops it; and
				// killed, the wrapper would leave the server behind.
				if wrapped, err := os.FindProcess(pid); err == nil {
					_ = wrapped.Kill()
				}
				c.kill()
				return nil, fmt.Errorf("%s answered from process %d, which %s started as a child; "+
					"%s must be the server itself, or a script that execs it", probe, pid, bin, TestBin)
			default:
				c.kill()
				return nil, errPortTaken
			}
		}
		if time.Now().After(end) {
			c.kill()
			return nil, fmt.Errorf("%s did not answer within %v; it wrote:\n%s", probe, readyLimit, log.since(c.from))
		}
		time.Sleep(poll)
	}
}

// shutdown sends SIGTERM and waits for the exit, as a deploy stops the server. A server that is
// still there after stopLimit, or that exits with an error, fails the test.
func (c *child) shutdown(t testing.TB) {
	t.Helper()
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("cannot send SIGTERM to the server: %v", err)
	}
	timer := time.NewTimer(stopLimit)
	defer timer.Stop()
	select {
	case <-c.exited:
	case <-timer.C:
		c.kill()
		t.Fatalf("the server did not exit within %v of SIGTERM; it wrote:\n%s", stopLimit, c.log.since(c.from))
	}
	if !c.cmd.ProcessState.Success() {
		t.Fatalf("the server exited with %s after SIGTERM; it wrote:\n%s", c.cmd.ProcessState, c.log.since(c.from))
	}
}

func (c *child) end() { c.kill() }

// kill kills the child if it still runs, and waits until it has exited.
func (c *child) kill() {
	select {
	case <-c.exited:
	default:
		_ = c.cmd.Process.Kill()
		<-c.exited
	}
}

// environment is what gives myllra serve this config, as name and value. Options and lists are
// set only when they hold something; flags only when they differ from the server's default.
//
// Anything that does not survive the trip through the environment fails the test here, before a
// server starts with a config the test did not ask for.
func environment(t testing.TB, cfg server.Config) [][2]string {
	t.Helper()
	env := toEnv(cfg)
	back, err := server.FromLookup(func(name string) (string, bool) {
		for _, kv := range env {
			if kv[0] == name {
				return kv[1], true
			}
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("the server would refuse this config: %v", err)
	}
	if again := toEnv(back); !slices.Equal(again, env) {
		t.Fatalf("this config does not survive the environment; the test asked for one thing and the "+
			"server would get another. Set the fields the way myllra serve would read them (no trailing "+
			"slash, lowercase domains, no empty values). These differ: %v", namesThatDiffer(env, again))
	}
	return env
}

// toEnv is cfg as environment variables. Every field of server.Config must be here; a test
// checks that each one changes what comes out.
func toEnv(cfg server.Config) [][2]string {
	env := [][2]string{
		{"DATABASE_URL", cfg.DatabaseURL},
		{"MYLLRA_BIND", cfg.Bind.Addr().String()},
		{"PORT", strconv.Itoa(int(cfg.Bind.Port()))},
		{"MYLLRA_PUBLIC_URL", cfg.PublicURL},
		{"MYLLRA_AUTH_FAIL_LIMIT", strconv.Itoa(cfg.AuthFailLimit)},
		{"MYLLRA_REGISTER_LIMIT", strconv.Itoa(cfg.RegisterLimit)},
		{"MYLLRA_SIGNIN_LIMIT", strconv.Itoa(cfg.SignInLimit)},
		{"MYLLRA_ATTACHMENT_MAX_BYTES", strconv.FormatInt(cfg.AttachmentMaxBytes, 10)},
		{"MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES", strconv.FormatInt(cfg.ChannelAttachmentBytes, 10)},
		{"MYLLRA_ATTACHMENT_RETENTION_DAYS", strconv.FormatUint(uint64(cfg.AttachmentRetentionDays), 10)},
		{"MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS", strconv.FormatUint(cfg.OAuthMaxTokenAgeSecs, 10)},
		{"MYLLRA_GOOGLE_ISSUER_URL", cfg.GoogleIssuerURL},
		{"MYLLRA_GOOGLE_AUTH_URL", cfg.GoogleAuthURL},
		{"MYLLRA_GOOGLE_TOKEN_URL", cfg.GoogleTokenURL},
		{"MYLLRA_GOOGLE_JWKS_URL", cfg.GoogleJWKSURL},
	}
	for _, opt := range []struct{ name, value string }{
		{"MYLLRA_MCP_EVENT_CALLBACK_HOST", cfg.MCPEventCallbackHost},
		{"MYLLRA_MANAGED_OAUTH_CLIENT_ID", cfg.ManagedOAuthClientID},
		{"MYLLRA_MANAGED_OAUTH_REDIRECT_URI", cfg.ManagedOAuthRedirectURI},
		{"MYLLRA_CANONICAL_URL", cfg.CanonicalURL},
		{"MYLLRA_CLIENT_MIN", cfg.ClientMin},
		{"MYLLRA_CLIENT_LATEST", cfg.ClientLatest},
		{"MYLLRA_RELEASES_URL", cfg.ReleasesURL},
	} {
		if opt.value != "" {
			env = append(env, [2]string{opt.name, opt.value})
		}
	}
	var pool *string
	if cfg.PoolSize != nil {
		n := strconv.FormatUint(uint64(*cfg.PoolSize), 10)
		pool = &n
	}
	for _, opt := range []struct {
		name  string
		value *string
	}{
		{"MYLLRA_ADMIN_TOKEN", cfg.AdminToken},
		{"MYLLRA_DB_POOL", pool},
		{"MYLLRA_ENCRYPTION_KEY", cfg.EncryptionKey},
		{"MYLLRA_TLS_CERT", cfg.TLSCert},
		{"MYLLRA_TLS_KEY", cfg.TLSKey},
		{"MYLLRA_OAUTH_ISSUER", cfg.OAuthIssuer},
		{"MYLLRA_OAUTH_JWKS_URL", cfg.OAuthJWKSURL},
		{"MYLLRA_OAUTH_INTROSPECTION_URL", cfg.OAuthIntrospectionURL},
		{"MYLLRA_OAUTH_CLIENT_ID", cfg.OAuthClientID},
		{"MYLLRA_OAUTH_CLIENT_SECRET", cfg.OAuthClientSecret},
		{"MYLLRA_OAUTH_AUDIENCE", cfg.OAuthAudience},
		{"MYLLRA_GOOGLE_CLIENT_ID", cfg.GoogleClientID},
		{"MYLLRA_GOOGLE_CLIENT_SECRET", cfg.GoogleClientSecret},
	} {
		if opt.value != nil {
			env = append(env, [2]string{opt.name, *opt.value})
		}
	}
	for _, list := range []struct {
		name  string
		items []string
	}{
		{"MYLLRA_ALLOWED_ORIGINS", cfg.AllowedOrigins},
		{"MYLLRA_OAUTH_ALLOWED_DOMAINS", cfg.OAuthAllowedDomains},
		{"MYLLRA_GOOGLE_ALLOWED_DOMAINS", cfg.GoogleAllowedDomains},
	} {
		if len(list.items) > 0 {
			env = append(env, [2]string{list.name, strings.Join(list.items, ",")})
		}
	}
	// Each flag with the value that is not the server's default.
	for _, flag := range []struct {
		name  string
		set   bool
		value string
	}{
		{"MYLLRA_WEBHOOKS_LOCAL", cfg.WebhooksLocal, "1"},
		{"MYLLRA_TLS_13_ONLY", cfg.TLS13Only, "1"},
		{"MYLLRA_TRUST_PROXY", cfg.TrustProxy, "1"},
		{"MYLLRA_GOOGLE_AUTO_PROVISION", !cfg.GoogleAutoProvision, "0"},
	} {
		if flag.set {
			env = append(env, [2]string{flag.name, flag.value})
		}
	}
	return env
}

// namesThatDiffer are the names whose values differ between two environments; never the
// values, which may be secrets.
func namesThatDiffer(a, b [][2]string) []string {
	value := func(env [][2]string, name string) (string, bool) {
		for _, kv := range env {
			if kv[0] == name {
				return kv[1], true
			}
		}
		return "", false
	}
	var names []string
	for _, kv := range slices.Concat(a, b) {
		va, oka := value(a, kv[0])
		vb, okb := value(b, kv[0])
		if (va != vb || oka != okb) && !slices.Contains(names, kv[0]) {
			names = append(names, kv[0])
		}
	}
	slices.Sort(names)
	return names
}

// freePort is a port that is free right now: bind it, read it, let it go. Another process may
// take it before the server does; startChild then tries another.
func freePort(t testing.TB, ip netip.Addr) uint16 {
	t.Helper()
	l, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String())
	if err != nil {
		t.Fatalf("cannot find a free port on %s: %v", ip, err)
	}
	defer l.Close()
	return uint16(l.Addr().(*net.TCPAddr).Port)
}

// probeURL is /healthz at the address the server listens on; an unspecified address is reached
// on the loopback.
func probeURL(cfg server.Config) string {
	ip := cfg.Bind.Addr()
	if ip.IsUnspecified() {
		ip = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	scheme := "http"
	if cfg.TLSCert != nil {
		scheme = "https"
	}
	return scheme + "://" + netip.AddrPortFrom(ip, cfg.Bind.Port()).String() + "/healthz"
}

// holder is the process that holds the socket listening on port: the child itself, a process
// the child started (as a wrapper script does that does not exec), or 0 for someone else or no
// one this user may see. Only Linux can tell, through /proc; elsewhere it trusts that whoever
// answered on the port is the child.
func holder(child int, port uint16) int {
	if runtime.GOOS != "linux" {
		return child
	}
	sockets := listeningSockets(port)
	if holds(child, sockets) {
		return child
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range procs {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || !holds(pid, sockets) {
			continue
		}
		if descendsFrom(pid, child) {
			return pid
		}
		return 0
	}
	return 0
}

// listeningSockets are the sockets that listen on port, as /proc/<pid>/fd names them:
// socket:[<inode>].
func listeningSockets(port uint16) []string {
	var sockets []string
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		text, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		// sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
		for _, line := range strings.Split(string(text), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 {
				continue
			}
			_, hex, _ := strings.Cut(fields[1], ":")
			local, err := strconv.ParseUint(hex, 16, 16)
			// 0A is LISTEN.
			if err == nil && fields[3] == "0A" && uint16(local) == port {
				sockets = append(sockets, "socket:["+fields[9]+"]")
			}
		}
	}
	return sockets
}

// holds reports whether process pid has one of sockets open.
func holds(pid int, sockets []string) bool {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	fds, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && slices.Contains(sockets, target) {
			return true
		}
	}
	return false
}

// descendsFrom reports whether ancestor started pid, or started a process that did.
func descendsFrom(pid, ancestor int) bool {
	for pid > 1 {
		// /proc/<pid>/stat is "pid (comm) state ppid ..."; comm may hold spaces and parentheses.
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return false
		}
		i := strings.LastIndexByte(string(stat), ')')
		if i < 0 {
			return false
		}
		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) < 2 {
			return false
		}
		parent, err := strconv.Atoi(fields[1])
		if err != nil {
			return false
		}
		if parent == ancestor {
			return true
		}
		pid = parent
	}
	return false
}
