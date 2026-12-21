package server

import (
	"errors"
	"fmt"
	"net/netip"
	neturl "net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// FromLookup reads the configuration from the environment (every MYLLRA_ name also under its
// MYLLER_ name), with the Rust build's error texts. SPEC.md, "Config", lists the variables.
//
// A value that is not UTF-8 counts as unset, as std::env::var(..).ok() had it. A failure to
// read a number or an address says which variable and why, then what the parser said, the way
// anyhow printed a context above its cause.
func FromLookup(get api.Lookup) (Config, error) {
	env := envReader{get: utf8Only(get)}
	cfg := DefaultConfig()

	url, ok := env.nonEmpty("DATABASE_URL")
	if !ok {
		return Config{}, errors.New("DATABASE_URL is not set; point it at the Postgres database")
	}
	cfg.DatabaseURL = url

	port := uint16(DefaultPort)
	if raw, ok := env.nonEmpty("PORT"); ok {
		n, err := parseUint(raw, 16)
		if err != nil {
			return Config{}, fmt.Errorf("PORT is %s; set it to a number from 0 to 65535: %w", rustcompat.Debug(raw), err)
		}
		port = uint16(n)
	}
	ip := netip.IPv4Unspecified()
	if raw, ok := env.nonEmpty("MYLLRA_BIND"); ok {
		parsed, err := parseIP(raw)
		if err != nil {
			return Config{}, fmt.Errorf("MYLLRA_BIND is %s; set it to an IP address: %w", rustcompat.Debug(raw), err)
		}
		ip = parsed
	}
	cfg.Bind = netip.AddrPortFrom(ip, port)

	cfg.PublicURL = fmt.Sprintf("http://localhost:%d", port)
	if raw, ok := env.nonEmpty("MYLLRA_PUBLIC_URL"); ok {
		cfg.PublicURL = raw
	}
	cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")

	for _, v := range []struct {
		name string
		into *string
	}{{"MYLLRA_CLIENT_MIN", &cfg.ClientMin}, {"MYLLRA_CLIENT_LATEST", &cfg.ClientLatest}} {
		if raw, ok := env.nonEmpty(v.name); ok {
			trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
			if _, _, _, ok := api.VersionTriple(trimmed); !ok {
				return Config{}, fmt.Errorf("%s is %s; set it to a version such as 0.12.1", v.name, rustcompat.Debug(raw))
			}
			*v.into = trimmed
		}
	}
	if raw, ok := env.nonEmpty("MYLLRA_CANONICAL_URL"); ok {
		if !webAddress(raw) {
			return Config{}, fmt.Errorf("MYLLRA_CANONICAL_URL is %s; set it to the address clients should use, "+
				"such as https://myllra.example.com", rustcompat.Debug(raw))
		}
		cfg.CanonicalURL = strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	if raw, ok := env.nonEmpty("MYLLRA_RELEASES_URL"); ok {
		if !webAddress(raw) {
			return Config{}, fmt.Errorf("MYLLRA_RELEASES_URL is %s; set it to an https address such as %s",
				rustcompat.Debug(raw), DefaultReleasesURL)
		}
		cfg.ReleasesURL = strings.TrimSpace(raw)
	}

	// Set but empty counts as not set, so a blank line in an env file switches it off.
	cfg.AdminToken = env.optional("MYLLRA_ADMIN_TOKEN")
	if raw, ok := env.nonEmpty("MYLLRA_DB_POOL"); ok {
		n, err := parseUint(raw, 32)
		if err != nil {
			return Config{}, fmt.Errorf("MYLLRA_DB_POOL is %s; set it to a whole number of connections: %w", rustcompat.Debug(raw), err)
		}
		size := uint32(n)
		cfg.PoolSize = &size
	}
	var err error
	if cfg.WebhooksLocal, err = env.flag("MYLLRA_WEBHOOKS_LOCAL", false); err != nil {
		return Config{}, err
	}
	cfg.EncryptionKey = env.optional("MYLLRA_ENCRYPTION_KEY")
	for _, size := range []struct {
		name string
		into *int64
	}{
		{"MYLLRA_ATTACHMENT_MAX_BYTES", &cfg.AttachmentMaxBytes},
		{"MYLLRA_ATTACHMENT_CHANNEL_MAX_BYTES", &cfg.ChannelAttachmentBytes},
	} {
		if raw, ok := env.nonEmpty(size.name); ok {
			n, err := parseUint(raw, 63)
			if err != nil {
				return Config{}, fmt.Errorf("%s is %s; set it to a whole number of bytes: %w", size.name, rustcompat.Debug(raw), err)
			}
			*size.into = int64(n)
		}
	}
	if raw, ok := env.nonEmpty("MYLLRA_ATTACHMENT_RETENTION_DAYS"); ok {
		n, err := parseUint(raw, 32)
		if err != nil {
			return Config{}, fmt.Errorf("MYLLRA_ATTACHMENT_RETENTION_DAYS is %s; set it to a whole number of days, 0 to keep files for good: %w",
				rustcompat.Debug(raw), err)
		}
		cfg.AttachmentRetentionDays = uint32(n)
	}
	cfg.TLSCert = env.optional("MYLLRA_TLS_CERT")
	cfg.TLSKey = env.optional("MYLLRA_TLS_KEY")
	if cfg.TLS13Only, err = env.flag("MYLLRA_TLS_13_ONLY", false); err != nil {
		return Config{}, err
	}
	if cfg.TrustProxy, err = env.flag("MYLLRA_TRUST_PROXY", false); err != nil {
		return Config{}, err
	}
	if raw, ok := env.nonEmpty("MYLLRA_ALLOWED_ORIGINS"); ok {
		cfg.AllowedOrigins = splitList(raw, func(s string) string { return strings.TrimRight(s, "/") })
	}
	for _, limit := range []struct {
		name string
		into *int
	}{
		{"MYLLRA_AUTH_FAIL_LIMIT", &cfg.AuthFailLimit},
		{"MYLLRA_REGISTER_LIMIT", &cfg.RegisterLimit},
		{"MYLLRA_SIGNIN_LIMIT", &cfg.SignInLimit},
	} {
		if raw, ok := env.nonEmpty(limit.name); ok {
			n, err := parseUint(raw, strconv.IntSize)
			if err != nil {
				return Config{}, fmt.Errorf("%s is %s; set it to a whole number: %w", limit.name, rustcompat.Debug(raw), err)
			}
			*limit.into = int(min(n, uint64(maxInt)))
		}
	}

	if issuer := env.optional("MYLLRA_OAUTH_ISSUER"); issuer != nil {
		trimmed := strings.TrimRight(*issuer, "/")
		cfg.OAuthIssuer = &trimmed
	}
	cfg.OAuthJWKSURL = env.optional("MYLLRA_OAUTH_JWKS_URL")
	cfg.OAuthIntrospectionURL = env.optional("MYLLRA_OAUTH_INTROSPECTION_URL")
	cfg.OAuthClientID = env.optional("MYLLRA_OAUTH_CLIENT_ID")
	cfg.OAuthClientSecret = env.optional("MYLLRA_OAUTH_CLIENT_SECRET")
	cfg.OAuthAudience = env.optional("MYLLRA_OAUTH_AUDIENCE")
	if raw, ok := env.nonEmpty("MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS"); ok {
		n, err := parseUint(raw, 64)
		if err != nil {
			return Config{}, fmt.Errorf("MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS is %s; set it to a whole number: %w", rustcompat.Debug(raw), err)
		}
		cfg.OAuthMaxTokenAgeSecs = n
	}
	cfg.OAuthAllowedDomains = env.domains("MYLLRA_OAUTH_ALLOWED_DOMAINS")

	cfg.MCPEventCallbackHost = env.or("MYLLRA_MCP_EVENT_CALLBACK_HOST", "")
	cfg.ManagedOAuthClientID = env.or("MYLLRA_MANAGED_OAUTH_CLIENT_ID", "")
	cfg.ManagedOAuthRedirectURI = env.or("MYLLRA_MANAGED_OAUTH_REDIRECT_URI", "")
	cfg.GoogleClientID = env.optional("MYLLRA_GOOGLE_CLIENT_ID")
	cfg.GoogleClientSecret = env.optional("MYLLRA_GOOGLE_CLIENT_SECRET")
	cfg.GoogleAllowedDomains = env.domains("MYLLRA_GOOGLE_ALLOWED_DOMAINS")
	if cfg.GoogleAutoProvision, err = env.flag("MYLLRA_GOOGLE_AUTO_PROVISION", true); err != nil {
		return Config{}, err
	}
	cfg.GoogleIssuerURL = strings.TrimRight(env.or("MYLLRA_GOOGLE_ISSUER_URL", oauthbroker.DefaultIssuerURL), "/")
	cfg.GoogleAuthURL = env.or("MYLLRA_GOOGLE_AUTH_URL", oauthbroker.DefaultAuthURL)
	cfg.GoogleTokenURL = env.or("MYLLRA_GOOGLE_TOKEN_URL", oauthbroker.DefaultTokenURL)
	cfg.GoogleJWKSURL = env.or("MYLLRA_GOOGLE_JWKS_URL", oauthbroker.DefaultJWKSURL)

	if err := cfg.Check(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

const maxInt = int(^uint(0) >> 1)

// envReader reads settings, each MYLLRA_ name also under its name from before the rename.
type envReader struct{ get api.Lookup }

func (e envReader) value(name string) (string, bool) { return api.EnvWithLegacy(e.get, name) }

// nonEmpty is a setting that is set and not empty.
func (e envReader) nonEmpty(name string) (string, bool) {
	v, ok := e.value(name)
	return v, ok && v != ""
}

// optional is nonEmpty as a pointer, nil when unset or empty.
func (e envReader) optional(name string) *string {
	if v, ok := e.nonEmpty(name); ok {
		return &v
	}
	return nil
}

// or is the setting, or fallback when it is unset or empty.
func (e envReader) or(name, fallback string) string {
	if v, ok := e.nonEmpty(name); ok {
		return v
	}
	return fallback
}

// flag reads a switch: unset or empty is fallback, 1 or true is on, 0 or false is off.
func (e envReader) flag(name string, fallback bool) (bool, error) {
	v, _ := e.value(name)
	switch v {
	case "":
		return fallback, nil
	case "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	}
	return false, fmt.Errorf("%s is %s; set it to 1 or leave it out", name, rustcompat.Debug(v))
}

// domains reads a comma-separated list of domains, trimmed and in lower case.
func (e envReader) domains(name string) []string {
	raw, ok := e.nonEmpty(name)
	if !ok {
		return nil
	}
	return splitList(raw, asciiLower)
}

// splitList splits raw at commas, trims each item, passes it through clean and keeps the ones
// that are not empty.
func splitList(raw string, clean func(string) string) []string {
	var out []string
	for item := range strings.SplitSeq(raw, ",") {
		if item = clean(strings.TrimSpace(item)); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// utf8Only hides values that are not UTF-8, which std::env::var did not return.
func utf8Only(get api.Lookup) api.Lookup {
	return func(name string) (string, bool) {
		v, ok := get(name)
		if !ok || !utf8.ValidString(v) {
			return "", false
		}
		return v, true
	}
}

// The texts of Rust's ParseIntError and AddrParseError, which follow the context in an error.
var (
	errEmpty        = errors.New("cannot parse integer from empty string")
	errInvalidDigit = errors.New("invalid digit found in string")
	errTooLarge     = errors.New("number too large to fit in target type")
	errBadIP        = errors.New("invalid IP address syntax")
)

// parseUint reads a whole number as Rust's str::parse does for an unsigned integer of bits
// bits: decimal digits only, after at most one leading '+'.
func parseUint(s string, bits int) (uint64, error) {
	if s == "" {
		return 0, errEmpty
	}
	digits := s
	if digits[0] == '+' {
		digits = digits[1:]
		if digits == "" {
			return 0, errInvalidDigit
		}
	}
	limit := uint64(1)<<bits - 1
	if bits >= 64 {
		limit = ^uint64(0)
	}
	var n uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, errInvalidDigit
		}
		d := uint64(c - '0')
		if n > (limit-d)/10 {
			return 0, errTooLarge
		}
		n = n*10 + d
	}
	return n, nil
}

// parseIP reads an IPv4 or IPv6 address as Rust's IpAddr does: no zone, no brackets, no port.
func parseIP(s string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(s)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, errBadIP
	}
	return ip, nil
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// webAddress reports whether raw is an http or https address with a host.
func webAddress(raw string) bool {
	u, err := neturl.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}
