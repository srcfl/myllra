package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/rustcompat"
)

const (
	// MinAdminTokenChars is the shortest admin token the server takes.
	MinAdminTokenChars = 32
	// MaxAttachmentBytes is the most MYLLRA_ATTACHMENT_MAX_BYTES may be: an upload is held in
	// memory while it is checked and sealed.
	MaxAttachmentBytes = 100 << 20
	// DefaultPort is PORT when unset.
	DefaultPort = 8787
	// DrainTimeout is how long requests in flight may run after a stop; CloseTimeout how long
	// the workers and the pool may take to finish after that. Together they stay inside the
	// 10 seconds SPEC.md allows.
	DrainTimeout = 8 * time.Second
	CloseTimeout = db.CloseTimeout
)

// Config is how the server runs. String hides every secret (the admin token, the encryption key,
// client secrets, the database password).
type Config struct {
	MCPEventCallbackHost string
	DatabaseURL          string
	// Bind is the address to listen on. Port 0 picks a free port; tests use that.
	Bind netip.AddrPort
	// AdminToken switches the admin API on; nil leaves it off.
	AdminToken *string
	// PublicURL is the address clients reach the server at, without a trailing slash.
	PublicURL string
	// CanonicalURL is MYLLRA_CANONICAL_URL, without a trailing slash: the address the server
	// tells clients to use, and warns those that reach it at another. "" says none.
	CanonicalURL string
	// ClientMin is MYLLRA_CLIENT_MIN, the oldest myllra the server supports; "" means
	// core.DefaultMinClient.
	ClientMin string
	// ClientLatest is MYLLRA_CLIENT_LATEST, the newest release when the operator pins it; ""
	// leaves it to ReleasesURL, else this build's version.
	ClientLatest string
	// ReleasesURL is MYLLRA_RELEASES_URL: a GitHub "latest release" address the server reads
	// every 10 minutes for the newest release. "" reads none.
	ReleasesURL string
	// PoolSize is the number of database connections for requests; nil means db.DefaultPoolSize.
	PoolSize *uint32
	// WebhooksLocal lets webhooks use http and reach this machine and private networks.
	WebhooksLocal bool
	// EncryptionKey is MYLLRA_ENCRYPTION_KEY: the master key for webhook secrets and attachments
	// at rest. Without it the server takes no attachment.
	EncryptionKey *string
	// AttachmentMaxBytes is MYLLRA_ATTACHMENT_MAX_BYTES, the largest file the server takes, and
	// ChannelAttachmentBytes MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES, what one channel's files may
	// take together.
	AttachmentMaxBytes     int64
	ChannelAttachmentBytes int64
	// AttachmentRetentionDays is MYLLRA_ATTACHMENT_RETENTION_DAYS: how many days a channel keeps
	// a file unless it has a retention of its own, 0 to api.MaxAttachmentRetentionDays; 0 keeps
	// files for good.
	AttachmentRetentionDays uint32
	TLSCert                 *string
	TLSKey                  *string
	TLS13Only               bool
	TrustProxy              bool
	// AllowedOrigins are further browser origins for /mcp.
	AllowedOrigins []string
	AuthFailLimit  int
	// RegisterLimit is MYLLRA_REGISTER_LIMIT, the OAuth clients one client address may register
	// an hour; SignInLimit is MYLLRA_SIGNIN_LIMIT, the sign-ins it may start a minute.
	RegisterLimit int
	SignInLimit   int

	OAuthIssuer           *string
	OAuthJWKSURL          *string
	OAuthIntrospectionURL *string
	OAuthClientID         *string
	OAuthClientSecret     *string
	OAuthAudience         *string
	OAuthMaxTokenAgeSecs  uint64
	OAuthAllowedDomains   []string

	ManagedOAuthClientID    string
	ManagedOAuthRedirectURI string
	GoogleClientID          *string
	GoogleClientSecret      *string
	GoogleAllowedDomains    []string
	GoogleAutoProvision     bool
	GoogleIssuerURL         string
	GoogleAuthURL           string
	GoogleTokenURL          string
	GoogleJWKSURL           string
}

// DefaultConfig is Config::default().
func DefaultConfig() Config {
	return Config{
		Bind:                    netip.AddrPortFrom(netip.IPv4Unspecified(), DefaultPort),
		PublicURL:               "http://localhost:8787",
		AuthFailLimit:           limits.DefaultAuthFailPerMinute,
		AttachmentMaxBytes:      api.DefaultAttachmentMaxBytes,
		ChannelAttachmentBytes:  api.DefaultChannelAttachmentBytes,
		AttachmentRetentionDays: api.DefaultAttachmentRetentionDays,
		RegisterLimit:           limits.DefaultRegistrationsPerHour,
		SignInLimit:             limits.DefaultSignInsPerMinute,
		OAuthMaxTokenAgeSecs:    uint64(extoauth.DefaultMaxTokenAge / time.Second),
		GoogleAutoProvision:     true,
		GoogleIssuerURL:         oauthbroker.DefaultIssuerURL,
		GoogleAuthURL:           oauthbroker.DefaultAuthURL,
		GoogleTokenURL:          oauthbroker.DefaultTokenURL,
		GoogleJWKSURL:           oauthbroker.DefaultJWKSURL,
	}
}

// Check refuses a configuration the server cannot run with.
func (c *Config) Check() error {
	if c.PoolSize != nil && *c.PoolSize == 0 {
		return errors.New("MYLLRA_DB_POOL is 0; the server needs at least 1 database connection")
	}
	for _, limit := range []struct {
		name  string
		value int
	}{{"MYLLRA_AUTH_FAIL_LIMIT", c.AuthFailLimit}, {"MYLLRA_REGISTER_LIMIT", c.RegisterLimit}, {"MYLLRA_SIGNIN_LIMIT", c.SignInLimit}} {
		if limit.value < 1 {
			return fmt.Errorf("%s is %d; set it to at least 1", limit.name, limit.value)
		}
	}
	if c.AttachmentMaxBytes < 1 || c.AttachmentMaxBytes > MaxAttachmentBytes {
		return fmt.Errorf("MYLLRA_ATTACHMENT_MAX_BYTES is %d; set it to a number of bytes from 1 to %d (100 MiB)",
			c.AttachmentMaxBytes, MaxAttachmentBytes)
	}
	if c.ChannelAttachmentBytes < c.AttachmentMaxBytes {
		return fmt.Errorf("MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES is %d, less than MYLLRA_ATTACHMENT_MAX_BYTES (%d); "+
			"a channel must have room for at least one file", c.ChannelAttachmentBytes, c.AttachmentMaxBytes)
	}
	if c.AttachmentRetentionDays > api.MaxAttachmentRetentionDays {
		return fmt.Errorf("MYLLRA_ATTACHMENT_RETENTION_DAYS is %d; set it to a number of days from 0 (keep files for good) to %d",
			c.AttachmentRetentionDays, api.MaxAttachmentRetentionDays)
	}
	if c.AdminToken != nil && utf8.RuneCountInString(*c.AdminToken) < MinAdminTokenChars {
		return fmt.Errorf("MYLLRA_ADMIN_TOKEN has fewer than %d characters; "+
			"use a longer one, such as from `openssl rand -base64 32`", MinAdminTokenChars)
	}
	if c.EncryptionKey != nil && utf8.RuneCountInString(*c.EncryptionKey) < crypto.MinEncryptionKeyChars {
		return fmt.Errorf("MYLLRA_ENCRYPTION_KEY has fewer than %d characters; "+
			"use a longer one, such as from `openssl rand -base64 32`", crypto.MinEncryptionKeyChars)
	}
	if (c.TLSCert != nil) != (c.TLSKey != nil) {
		return errors.New("set both MYLLRA_TLS_CERT and MYLLRA_TLS_KEY, or leave both out")
	}
	if err := oauthbroker.CheckManagedClient(c.ManagedOAuthClientID, c.ManagedOAuthRedirectURI); err != nil {
		return err
	}
	if c.ManagedOAuthClientID != "" && c.GoogleClientID == nil {
		return errors.New("MYLLRA_MANAGED_OAUTH_CLIENT_ID requires the Google OAuth broker")
	}
	if c.GoogleClientSecret != nil && c.GoogleClientID == nil {
		return errors.New("set MYLLRA_GOOGLE_CLIENT_ID alongside MYLLRA_GOOGLE_CLIENT_SECRET")
	}
	for _, v := range []struct{ name, value string }{{"MYLLRA_CLIENT_MIN", c.ClientMin}, {"MYLLRA_CLIENT_LATEST", c.ClientLatest}} {
		if _, _, _, ok := api.VersionTriple(v.value); v.value != "" && !ok {
			return fmt.Errorf("%s is %s; set it to a version such as 0.12.1", v.name, rustcompat.Debug(v.value))
		}
	}
	for _, v := range []struct{ name, value string }{{"MYLLRA_CANONICAL_URL", c.CanonicalURL}, {"MYLLRA_RELEASES_URL", c.ReleasesURL}} {
		if v.value != "" && !webAddress(v.value) {
			return fmt.Errorf("%s is %s; set it to an http or https address", v.name, rustcompat.Debug(v.value))
		}
	}
	return nil
}

// String shows the configuration as the Rust build's Debug did, with every secret hidden: the
// database password, the admin token, the encryption key and the client secrets.
func (c Config) String() string {
	hidden := func(v *string) string {
		if v == nil {
			return "None"
		}
		return `Some("[hidden]")`
	}
	opt := func(v *string) string {
		if v == nil {
			return "None"
		}
		return "Some(" + rustcompat.Debug(*v) + ")"
	}
	list := func(items []string) string {
		quoted := make([]string, len(items))
		for i, s := range items {
			quoted[i] = rustcompat.Debug(s)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}
	pool := "None"
	if c.PoolSize != nil {
		pool = "Some(" + strconv.FormatUint(uint64(*c.PoolSize), 10) + ")"
	}
	fields := []struct{ name, value string }{
		{"database_url", rustcompat.Debug(hidePassword(c.DatabaseURL))},
		{"bind", c.Bind.String()},
		{"admin_token", hidden(c.AdminToken)},
		{"public_url", rustcompat.Debug(c.PublicURL)},
		{"pool_size", pool},
		{"webhooks_local", strconv.FormatBool(c.WebhooksLocal)},
		{"encryption_key", hidden(c.EncryptionKey)},
		{"tls_cert", opt(c.TLSCert)},
		{"tls_13_only", strconv.FormatBool(c.TLS13Only)},
		{"trust_proxy", strconv.FormatBool(c.TrustProxy)},
		{"allowed_origins", list(c.AllowedOrigins)},
		{"auth_fail_limit", strconv.Itoa(c.AuthFailLimit)},
		{"oauth_issuer", opt(c.OAuthIssuer)},
		{"oauth_audience", opt(c.OAuthAudience)},
		{"oauth_allowed_domains", list(c.OAuthAllowedDomains)},
		{"google_client_id", opt(c.GoogleClientID)},
		{"google_client_secret", hidden(c.GoogleClientSecret)},
		{"google_allowed_domains", list(c.GoogleAllowedDomains)},
		{"google_auto_provision", strconv.FormatBool(c.GoogleAutoProvision)},
		{"google_issuer_url", rustcompat.Debug(c.GoogleIssuerURL)},
	}
	var b strings.Builder
	b.WriteString("Config { ")
	for i, f := range fields {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(f.name + ": " + f.value)
	}
	b.WriteString(" }")
	return b.String()
}

// LogValue keeps the secrets out of the log as well.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }

// hidePassword turns postgres://user:secret@host/db into postgres://user:***@host/db.
func hidePassword(url string) string {
	schemeEnd := strings.Index(url, "://")
	if schemeEnd < 0 {
		return url
	}
	schemeEnd += len("://")
	rest := url[schemeEnd:]
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return url
	}
	userInfo := rest[:at]
	colon := strings.IndexByte(userInfo, ':')
	if colon < 0 {
		return url
	}
	return url[:schemeEnd] + userInfo[:colon] + ":***" + rest[at:]
}
