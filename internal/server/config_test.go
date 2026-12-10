package server

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/oauthbroker"
)

func config(vars ...string) (Config, error) {
	env := map[string]string{}
	for i := 0; i+1 < len(vars); i += 2 {
		env[vars[i]] = vars[i+1]
	}
	return FromLookup(func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	})
}

func mustConfig(t *testing.T, vars ...string) Config {
	t.Helper()
	c, err := config(vars...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func failure(t *testing.T, vars ...string) string {
	t.Helper()
	_, err := config(vars...)
	if err == nil {
		t.Fatalf("%v was taken", vars)
	}
	return err.Error()
}

// mod.rs tests::defaults
func TestDefaults(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "postgres://localhost/k")
	if c.Bind != netip.MustParseAddrPort("0.0.0.0:8787") || c.PublicURL != "http://localhost:8787" ||
		c.AdminToken != nil || c.PoolSize != nil || c.WebhooksLocal {
		t.Fatalf("%v", c)
	}
	if c.AuthFailLimit != 60 || c.RegisterLimit != 60 || c.SignInLimit != 60 || c.OAuthMaxTokenAgeSecs != 3600 || !c.GoogleAutoProvision ||
		c.GoogleIssuerURL != oauthbroker.DefaultIssuerURL || c.GoogleJWKSURL != oauthbroker.DefaultJWKSURL {
		t.Fatalf("%v", c)
	}
}

// mod.rs tests::webhooks_local
func TestWebhooksLocal(t *testing.T) {
	on := func(v string) (Config, error) { return config("DATABASE_URL", "x", "MYLLRA_WEBHOOKS_LOCAL", v) }
	for v, want := range map[string]bool{"1": true, "true": true, "": false, "0": false, "false": false} {
		c, err := on(v)
		if err != nil || c.WebhooksLocal != want {
			t.Errorf("%q: %v %v", v, c.WebhooksLocal, err)
		}
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_WEBHOOKS_LOCAL", "yes please"); got != `MYLLRA_WEBHOOKS_LOCAL is "yes please"; set it to 1 or leave it out` {
		t.Fatal(got)
	}
}

// mod.rs tests::pool_size
func TestPoolSize(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_DB_POOL", "4")
	if c.PoolSize == nil || *c.PoolSize != 4 {
		t.Fatalf("%v", c.PoolSize)
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_DB_POOL", "0"); got != "MYLLRA_DB_POOL is 0; the server needs at least 1 database connection" {
		t.Fatal(got)
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_DB_POOL", "many"); got != `MYLLRA_DB_POOL is "many"; set it to a whole number of connections: invalid digit found in string` {
		t.Fatal(got)
	}
}

// mod.rs tests::database_url_is_required
func TestDatabaseURLIsRequired(t *testing.T) {
	for _, vars := range [][]string{nil, {"DATABASE_URL", ""}} {
		if got := failure(t, vars...); got != "DATABASE_URL is not set; point it at the Postgres database" {
			t.Fatal(got)
		}
	}
}

// mod.rs tests::port_bind_and_public_url
func TestPortBindAndPublicURL(t *testing.T) {
	c := mustConfig(t,
		"DATABASE_URL", "postgres://x/y",
		"PORT", "9000",
		"MYLLRA_BIND", "127.0.0.1",
		"MYLLRA_PUBLIC_URL", "https://myllra.example/")
	if c.Bind != netip.MustParseAddrPort("127.0.0.1:9000") || c.PublicURL != "https://myllra.example" {
		t.Fatalf("%v", c)
	}
	if got := failure(t, "DATABASE_URL", "x", "PORT", "huge"); got != `PORT is "huge"; set it to a number from 0 to 65535: invalid digit found in string` {
		t.Fatal(got)
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_BIND", "here"); got != `MYLLRA_BIND is "here"; set it to an IP address: invalid IP address syntax` {
		t.Fatal(got)
	}
	// Without MYLLRA_PUBLIC_URL the public address follows the port, and every trailing slash
	// goes.
	c = mustConfig(t, "DATABASE_URL", "x", "PORT", "9001", "MYLLRA_BIND", "::1")
	if c.PublicURL != "http://localhost:9001" || c.Bind.String() != "[::1]:9001" {
		t.Fatalf("%v", c)
	}
	if c = mustConfig(t, "DATABASE_URL", "x", "MYLLRA_PUBLIC_URL", "https://a.example///"); c.PublicURL != "https://a.example" {
		t.Fatal(c.PublicURL)
	}
}

// Numbers are read as Rust's str::parse reads them, with its error texts after the context.
func TestNumbersAreReadAsRustReadsThem(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x", "PORT", "+0", "MYLLRA_AUTH_FAIL_LIMIT", "+7", "MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS", "18446744073709551615")
	if c.Bind.Port() != 0 || c.AuthFailLimit != 7 || c.OAuthMaxTokenAgeSecs != 18446744073709551615 {
		t.Fatalf("%v", c)
	}
	for _, tc := range []struct{ name, value, want string }{
		{"PORT", "65536", `PORT is "65536"; set it to a number from 0 to 65535: number too large to fit in target type`},
		{"PORT", "-1", `PORT is "-1"; set it to a number from 0 to 65535: invalid digit found in string`},
		{"PORT", "+", `PORT is "+"; set it to a number from 0 to 65535: invalid digit found in string`},
		{"PORT", " 80", `PORT is " 80"; set it to a number from 0 to 65535: invalid digit found in string`},
		{"PORT", "99999x", `PORT is "99999x"; set it to a number from 0 to 65535: number too large to fit in target type`},
		{"MYLLRA_DB_POOL", "4294967296", `MYLLRA_DB_POOL is "4294967296"; set it to a whole number of connections: number too large to fit in target type`},
		{"MYLLRA_AUTH_FAIL_LIMIT", "lots", `MYLLRA_AUTH_FAIL_LIMIT is "lots"; set it to a whole number: invalid digit found in string`},
		{"MYLLRA_AUTH_FAIL_LIMIT", "0", "MYLLRA_AUTH_FAIL_LIMIT is 0; set it to at least 1"},
		{"MYLLRA_REGISTER_LIMIT", "20/h", `MYLLRA_REGISTER_LIMIT is "20/h"; set it to a whole number: invalid digit found in string`},
		{"MYLLRA_REGISTER_LIMIT", "0", "MYLLRA_REGISTER_LIMIT is 0; set it to at least 1"},
		{"MYLLRA_SIGNIN_LIMIT", "-1", `MYLLRA_SIGNIN_LIMIT is "-1"; set it to a whole number: invalid digit found in string`},
		{"MYLLRA_SIGNIN_LIMIT", "0", "MYLLRA_SIGNIN_LIMIT is 0; set it to at least 1"},
		{"MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS", "1h", `MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS is "1h"; set it to a whole number: invalid digit found in string`},
		{"MYLLRA_BIND", "fe80::1%eth0", `MYLLRA_BIND is "fe80::1%eth0"; set it to an IP address: invalid IP address syntax`},
		{"MYLLRA_BIND", "127.0.0.01", `MYLLRA_BIND is "127.0.0.01"; set it to an IP address: invalid IP address syntax`},
		{"MYLLRA_TLS_13_ONLY", "on", `MYLLRA_TLS_13_ONLY is "on"; set it to 1 or leave it out`},
		{"MYLLRA_TRUST_PROXY", "a\tb\"", `MYLLRA_TRUST_PROXY is "a\tb\""; set it to 1 or leave it out`},
		{"MYLLRA_GOOGLE_AUTO_PROVISION", "yes", `MYLLRA_GOOGLE_AUTO_PROVISION is "yes"; set it to 1 or leave it out`},
	} {
		if got := failure(t, "DATABASE_URL", "x", tc.name, tc.value); got != tc.want {
			t.Errorf("%s=%q:\n got %s\nwant %s", tc.name, tc.value, got, tc.want)
		}
	}
}

// mod.rs tests::admin_token_must_be_long_enough
func TestAdminTokenMustBeLongEnough(t *testing.T) {
	short, long := strings.Repeat("a", 31), strings.Repeat("a", 32)
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_ADMIN_TOKEN", short); got != "MYLLRA_ADMIN_TOKEN has fewer than 32 characters; use a longer one, such as from `openssl rand -base64 32`" {
		t.Fatal(got)
	}
	if c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_ADMIN_TOKEN", long); c.AdminToken == nil || *c.AdminToken != long {
		t.Fatal("a long token is taken")
	}
	if c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_ADMIN_TOKEN", ""); c.AdminToken != nil {
		t.Fatal("an empty token leaves the admin API off")
	}
	// Characters, not bytes.
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_ADMIN_TOKEN", strings.Repeat("å", 31)); !strings.HasPrefix(got, "MYLLRA_ADMIN_TOKEN has fewer than 32") {
		t.Fatal(got)
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_ENCRYPTION_KEY", "short"); got != "MYLLRA_ENCRYPTION_KEY has fewer than 32 characters; use a longer one, such as from `openssl rand -base64 32`" {
		t.Fatal(got)
	}
}

func TestTLSNeedsCertAndKeyAndGoogleItsClientID(t *testing.T) {
	want := "set both MYLLRA_TLS_CERT and MYLLRA_TLS_KEY, or leave both out"
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_TLS_CERT", "c.pem"); got != want {
		t.Fatal(got)
	}
	if got := failure(t, "DATABASE_URL", "x", "MYLLRA_TLS_KEY", "k.pem"); got != want {
		t.Fatal(got)
	}
	c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_TLS_CERT", "c.pem", "MYLLRA_TLS_KEY", "k.pem", "MYLLRA_TLS_13_ONLY", "true")
	if *c.TLSCert != "c.pem" || *c.TLSKey != "k.pem" || !c.TLS13Only {
		t.Fatalf("%v", c)
	}
}

// mod.rs tests::debug_hides_secrets
func TestDebugHidesSecrets(t *testing.T) {
	c := DefaultConfig()
	c.DatabaseURL = "postgres://myllra:topsecret@db:5432/myllra"
	c.Bind = netip.MustParseAddrPort("127.0.0.1:0")
	token, key, secret := strings.Repeat("x", 40), strings.Repeat("k", 40), "super-secret-value"
	c.AdminToken, c.EncryptionKey, c.GoogleClientSecret, c.OAuthClientSecret = &token, &key, &secret, &secret
	c.PublicURL = "http://localhost"
	var logged bytes.Buffer
	log, _ := NewLogger("info", &logged)
	log.Info("config", "config", c)
	for _, shown := range []string{c.String(), logged.String()} {
		for _, hidden := range []string{"topsecret", token, key, secret} {
			if strings.Contains(shown, hidden) {
				t.Fatalf("%s shows %s", shown, hidden)
			}
		}
		if !strings.Contains(shown, "postgres://myllra:***@db:5432/myllra") {
			t.Fatal(shown)
		}
	}
	want := `Config { database_url: "postgres://myllra:***@db:5432/myllra", bind: 127.0.0.1:0, ` +
		`admin_token: Some("[hidden]"), public_url: "http://localhost", pool_size: None, ` +
		`webhooks_local: false, encryption_key: Some("[hidden]"), tls_cert: None, tls_13_only: false, ` +
		`trust_proxy: false, allowed_origins: [], auth_fail_limit: 60, oauth_issuer: None, ` +
		`oauth_audience: None, oauth_allowed_domains: [], google_client_id: None, ` +
		`google_client_secret: Some("[hidden]"), google_allowed_domains: [], ` +
		`google_auto_provision: true, google_issuer_url: "https://accounts.google.com" }`
	if got := c.String(); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

// mod.rs tests::hide_password_leaves_urls_without_one
func TestHidePasswordLeavesURLsWithoutOne(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://db/k":           "postgres://db/k",
		"postgres://u@db/k":         "postgres://u@db/k",
		"not a url":                 "not a url",
		"postgres://u:p@ss@db/k":    "postgres://u:***@db/k",
		"postgres://u:p:q@db:5/k?x": "postgres://u:***@db:5/k?x",
	} {
		if got := hidePassword(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// mod.rs tests::log_levels
func TestLogLevels(t *testing.T) {
	if _, err := NewLogger("loud", nil); err == nil || err.Error() != `LOG_LEVEL is "loud"; set it to error, warn, info, debug or trace` {
		t.Fatalf("%v", err)
	}
	if _, err := NewLogger("INFO", nil); err == nil {
		t.Fatal("levels are lower case")
	}
	var out bytes.Buffer
	log, err := NewLogger("trace", &out)
	if err != nil {
		t.Fatal(err)
	}
	log.Log(t.Context(), LevelTrace, "deep")
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil || line["level"] != "TRACE" || line["msg"] != "deep" {
		t.Fatalf("%s %v", out.Bytes(), err)
	}
	out.Reset()
	log, _ = NewLogger("", &out)
	log.Debug("hidden")
	log.Info("shown")
	if strings.Contains(out.String(), "hidden") || !strings.Contains(out.String(), "shown") {
		t.Fatal(out.String())
	}
}

// mod.rs tests::google_oauth_env_parsing_and_secret_hiding
func TestGoogleOAuthEnvParsingAndSecretHiding(t *testing.T) {
	c := mustConfig(t,
		"DATABASE_URL", "postgres://x/y",
		"MYLLRA_GOOGLE_CLIENT_ID", "gid-123",
		"MYLLRA_GOOGLE_CLIENT_SECRET", "super-secret-value",
		"MYLLRA_GOOGLE_ALLOWED_DOMAINS", "Sourceful.Energy, example.com ",
		"MYLLRA_OAUTH_ALLOWED_DOMAINS", "Sourceful.Energy")
	if *c.GoogleClientID != "gid-123" || !slices.Equal(c.GoogleAllowedDomains, []string{"sourceful.energy", "example.com"}) ||
		!slices.Equal(c.OAuthAllowedDomains, []string{"sourceful.energy"}) || !c.GoogleAutoProvision ||
		c.GoogleIssuerURL != oauthbroker.DefaultIssuerURL {
		t.Fatalf("%v", c)
	}
	if strings.Contains(c.String(), "super-secret-value") {
		t.Fatal(c.String())
	}
	if off := mustConfig(t, "DATABASE_URL", "postgres://x/y", "MYLLRA_GOOGLE_AUTO_PROVISION", "false"); off.GoogleAutoProvision {
		t.Fatal("auto provision stays on")
	}
	if got := failure(t, "DATABASE_URL", "postgres://x/y", "MYLLRA_GOOGLE_CLIENT_SECRET", "only-secret"); got != "set MYLLRA_GOOGLE_CLIENT_ID alongside MYLLRA_GOOGLE_CLIENT_SECRET" {
		t.Fatal(got)
	}
}

func TestEverySettingIsReadAndTrimmedAsBefore(t *testing.T) {
	c := mustConfig(t,
		"DATABASE_URL", "postgres://x/y",
		"MYLLRA_TRUST_PROXY", "1",
		"MYLLRA_ALLOWED_ORIGINS", " https://a.example/ ,, https://b.example//,",
		"MYLLRA_OAUTH_ISSUER", "https://issuer.example/",
		"MYLLRA_OAUTH_JWKS_URL", "https://issuer.example/jwks",
		"MYLLRA_OAUTH_INTROSPECTION_URL", "https://issuer.example/introspect",
		"MYLLRA_OAUTH_CLIENT_ID", "cid",
		"MYLLRA_OAUTH_CLIENT_SECRET", "csecret",
		"MYLLRA_OAUTH_AUDIENCE", "https://myllra.example/mcp",
		"MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS", "600",
		"MYLLRA_GOOGLE_ISSUER_URL", "https://google.test//",
		"MYLLRA_GOOGLE_AUTH_URL", "https://google.test/auth/",
		"MYLLRA_GOOGLE_TOKEN_URL", "https://google.test/token",
		"MYLLRA_GOOGLE_JWKS_URL", "https://google.test/jwks",
		"MYLLRA_GOOGLE_ALLOWED_DOMAINS", "ÅÄÖ.Example")
	if !c.TrustProxy || !slices.Equal(c.AllowedOrigins, []string{"https://a.example", "https://b.example"}) ||
		*c.OAuthIssuer != "https://issuer.example" || *c.OAuthJWKSURL != "https://issuer.example/jwks" ||
		*c.OAuthIntrospectionURL != "https://issuer.example/introspect" || *c.OAuthClientID != "cid" ||
		*c.OAuthClientSecret != "csecret" || *c.OAuthAudience != "https://myllra.example/mcp" ||
		c.OAuthMaxTokenAgeSecs != 600 || c.GoogleIssuerURL != "https://google.test" ||
		c.GoogleAuthURL != "https://google.test/auth/" || c.GoogleTokenURL != "https://google.test/token" ||
		c.GoogleJWKSURL != "https://google.test/jwks" ||
		// to_ascii_lowercase leaves other letters as they are.
		!slices.Equal(c.GoogleAllowedDomains, []string{"ÅÄÖ.example"}) {
		t.Fatalf("%+v", c)
	}
}

// SPEC.md, "Names from before the rename": every MYLLRA_ setting is still read under MYLLER_,
// when the new name is unset or empty.
func TestTheNamesFromBeforeTheRenameStillWork(t *testing.T) {
	c := mustConfig(t,
		"DATABASE_URL", "postgres://x/y",
		"MYLLER_BIND", "127.0.0.1",
		"MYLLER_PUBLIC_URL", "https://old.example/",
		"MYLLER_ADMIN_TOKEN", strings.Repeat("o", 32),
		"MYLLER_DB_POOL", "3",
		"MYLLRA_WEBHOOKS_LOCAL", "",
		"MYLLER_WEBHOOKS_LOCAL", "1",
		"MYLLRA_GOOGLE_CLIENT_ID", "new",
		"MYLLER_GOOGLE_CLIENT_ID", "old")
	if c.Bind.Addr().String() != "127.0.0.1" || c.PublicURL != "https://old.example" || *c.AdminToken != strings.Repeat("o", 32) ||
		*c.PoolSize != 3 || !c.WebhooksLocal || *c.GoogleClientID != "new" {
		t.Fatalf("%v", c)
	}
	// Names that never had the prefix have no old name.
	if got := failure(t, "MYLLER_DATABASE_URL", "x"); got != "DATABASE_URL is not set; point it at the Postgres database" {
		t.Fatal(got)
	}
}

// std::env::var gives nothing for a value that is not UTF-8, so such a value counts as unset.
func TestAValueThatIsNotUTF8IsUnset(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_BIND", "\xff", "MYLLER_BIND", "127.0.0.2")
	if c.Bind.Addr().String() != "127.0.0.2" {
		t.Fatalf("%v", c.Bind)
	}
	if got := failure(t, "DATABASE_URL", "\xff"); got != "DATABASE_URL is not set; point it at the Postgres database" {
		t.Fatal(got)
	}
}

func TestCheckRefusesWhatFromLookupRefuses(t *testing.T) {
	c := DefaultConfig()
	zero := uint32(0)
	c.PoolSize = &zero
	if err := c.Check(); err == nil {
		t.Fatal("a pool of 0")
	}
	c = DefaultConfig()
	c.AuthFailLimit = 0
	if err := c.Check(); err == nil || err.Error() != "MYLLRA_AUTH_FAIL_LIMIT is 0; set it to at least 1" {
		t.Fatalf("%v", err)
	}
	c = DefaultConfig()
	c.RegisterLimit = 0
	if err := c.Check(); err == nil || err.Error() != "MYLLRA_REGISTER_LIMIT is 0; set it to at least 1" {
		t.Fatalf("%v", err)
	}
	c = DefaultConfig()
	c.SignInLimit = -1
	if err := c.Check(); err == nil || err.Error() != "MYLLRA_SIGNIN_LIMIT is -1; set it to at least 1" {
		t.Fatalf("%v", err)
	}
	c = DefaultConfig()
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
}

// The limits per client address on registrations and sign-ins are read like the failure limit.
func TestTheLimitsPerAddressAreSettings(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_REGISTER_LIMIT", "+5", "MYLLER_SIGNIN_LIMIT", "300")
	if c.RegisterLimit != 5 || c.SignInLimit != 300 {
		t.Fatalf("%v", c)
	}
}

// What the server tells clients: none of it is set by default; versions lose a leading v,
// addresses a trailing slash.
func TestClientSettings(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x")
	if c.CanonicalURL != "" || c.ClientMin != "" || c.ClientLatest != "" || c.ReleasesURL != "" {
		t.Fatalf("%+v", c)
	}
	c = mustConfig(t, "DATABASE_URL", "x",
		"MYLLRA_CANONICAL_URL", " https://sourceful.myllra.io/ ",
		"MYLLRA_CLIENT_MIN", "v0.5.0",
		"MYLLRA_CLIENT_LATEST", "0.13.1",
		"MYLLRA_RELEASES_URL", DefaultReleasesURL)
	if c.CanonicalURL != "https://sourceful.myllra.io" || c.ClientMin != "0.5.0" || c.ClientLatest != "0.13.1" ||
		c.ReleasesURL != DefaultReleasesURL {
		t.Fatalf("%+v", c)
	}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{
		{"MYLLRA_CLIENT_MIN", "soon"},
		{"MYLLRA_CLIENT_LATEST", "1.2"},
		{"MYLLRA_CANONICAL_URL", "sourceful.myllra.io"},
		{"MYLLRA_RELEASES_URL", "ftp://example.com/x"},
	} {
		if msg := failure(t, "DATABASE_URL", "x", bad[0], bad[1]); !strings.HasPrefix(msg, bad[0]+" is ") {
			t.Errorf("%s=%s: %s", bad[0], bad[1], msg)
		}
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.ClientMin = "soon" },
		func(c *Config) { c.ClientLatest = "x" },
		func(c *Config) { c.CanonicalURL = "nowhere" },
		func(c *Config) { c.ReleasesURL = "file:///etc/passwd" },
	} {
		c := DefaultConfig()
		change(&c)
		if c.Check() == nil {
			t.Errorf("Check took %+v", c)
		}
	}
}

// The attachment limits default to 10 MiB a file and 500 MiB a channel; a file is at most
// 100 MiB, and a channel has room for at least one.
func TestTheFileRetentionComesFromTheEnvironment(t *testing.T) {
	if c := mustConfig(t, "DATABASE_URL", "x"); c.AttachmentRetentionDays != 90 || c.Check() != nil {
		t.Fatalf("%d", c.AttachmentRetentionDays)
	}
	for raw, want := range map[string]uint32{"0": 0, "30": 30, "36500": 36500} {
		if c := mustConfig(t, "DATABASE_URL", "x", "MYLLRA_ATTACHMENT_RETENTION_DAYS", raw); c.AttachmentRetentionDays != want || c.Check() != nil {
			t.Errorf("%s: %d %v", raw, c.AttachmentRetentionDays, c.Check())
		}
	}
	if _, err := config("DATABASE_URL", "x", "MYLLRA_ATTACHMENT_RETENTION_DAYS", "36501"); err == nil ||
		err.Error() != "MYLLRA_ATTACHMENT_RETENTION_DAYS is 36501; set it to a number of days from 0 (keep files for good) to 36500" {
		t.Errorf("%v", err)
	}
	for _, raw := range []string{"90d", "-1"} {
		if _, err := config("DATABASE_URL", "x", "MYLLRA_ATTACHMENT_RETENTION_DAYS", raw); err == nil ||
			!strings.HasPrefix(err.Error(), "MYLLRA_ATTACHMENT_RETENTION_DAYS is \""+raw+"\"; set it to a whole number of days, 0 to keep files for good") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestAttachmentLimitsComeFromTheEnvironment(t *testing.T) {
	c := mustConfig(t, "DATABASE_URL", "x")
	if c.AttachmentMaxBytes != 10<<20 || c.ChannelAttachmentBytes != 500<<20 || c.Check() != nil {
		t.Fatalf("%d %d", c.AttachmentMaxBytes, c.ChannelAttachmentBytes)
	}
	c = mustConfig(t, "DATABASE_URL", "x", "MYLLRA_ATTACHMENT_MAX_BYTES", "1024", "MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES", "4096")
	if c.AttachmentMaxBytes != 1024 || c.ChannelAttachmentBytes != 4096 || c.Check() != nil {
		t.Fatalf("%d %d", c.AttachmentMaxBytes, c.ChannelAttachmentBytes)
	}
	if _, err := config("DATABASE_URL", "x", "MYLLRA_ATTACHMENT_MAX_BYTES", "10M"); err == nil ||
		!strings.HasPrefix(err.Error(), `MYLLRA_ATTACHMENT_MAX_BYTES is "10M"; set it to a whole number of bytes`) {
		t.Fatalf("%v", err)
	}
	for _, tc := range []struct {
		file, channel int64
		want          string
	}{
		{0, 500 << 20, "MYLLRA_ATTACHMENT_MAX_BYTES is 0; set it to a number of bytes from 1 to 104857600 (100 MiB)"},
		{100<<20 + 1, 500 << 20, "MYLLRA_ATTACHMENT_MAX_BYTES is 104857601; set it to a number of bytes from 1 to 104857600 (100 MiB)"},
		{2048, 1024, "MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES is 1024, less than MYLLRA_ATTACHMENT_MAX_BYTES (2048); a channel must have room for at least one file"},
	} {
		c := DefaultConfig()
		c.AttachmentMaxBytes, c.ChannelAttachmentBytes = tc.file, tc.channel
		if err := c.Check(); err == nil || err.Error() != tc.want {
			t.Errorf("%d %d: %v", tc.file, tc.channel, err)
		}
	}
}
