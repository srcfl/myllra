package client

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// Where the client finds the server, the key and the session label, and how myllra login
// writes the config file. Every function takes the environment as a lookup, so tests can hand
// it a map.

// FileConfig is the config file (TOML): ~/.config/myllra/config.toml. It holds url = "..." and,
// for each agent that has logged in on this machine, a table [agents.<handle>] with
// key = "...". Two tools on one machine, such as Claude Code and Codex, each have an agent of
// their own, so the file keeps their keys apart by name.
//
// A file from before myllra login wrote names has one key = "..." at the top instead. It still
// works; the next login gives that key its name. Other keys are ignored.
type FileConfig struct {
	URL *string `toml:"url,omitempty"`
	// Key is a key with no agent's name beside it, from an older login.
	Key    *string             `toml:"key,omitempty"`
	Agents map[string]AgentKey `toml:"agents,omitempty"`
}

// AgentKey is one agent's key in the config file, with what renews it after an OAuth login.
//
// After myllra login --oauth the key is a broker access token, which the server lets live an
// hour. The three optional fields are what the command line needs to get a new one by itself
// (RFC 6749 refresh grant), so a sign-in lasts as long as its refresh token instead of an hour.
// A key from --key has none of them.
type AgentKey struct {
	Key           string  `toml:"key"`
	RefreshToken  *string `toml:"refresh_token,omitempty"`
	ClientID      *string `toml:"client_id,omitempty"`
	TokenEndpoint *string `toml:"token_endpoint,omitempty"`
	// ExpiresAt is when the access token stops working, in seconds since 1970. The command line
	// renews it a little before.
	ExpiresAt *int64 `toml:"expires_at,omitempty"`
}

// CanRefresh reports whether the command line can renew this key by itself.
func (a AgentKey) CanRefresh() bool {
	for _, field := range []*string{a.RefreshToken, a.ClientID, a.TokenEndpoint} {
		if field == nil || *field == "" {
			return false
		}
	}
	return true
}

// String and LogValue keep the key out of anything printed.
func (a AgentKey) String() string { return "AgentKey{…}" }

// LogValue keeps the key out of the logs.
func (a AgentKey) LogValue() slog.Value { return slog.StringValue(a.String()) }

// String names whose keys the file holds, never the keys.
func (f FileConfig) String() string { return "FileConfig{" + f.Holders() + "}" }

// LogValue keeps the keys out of the logs.
func (f FileConfig) LogValue() slog.Value { return slog.StringValue(f.String()) }

// UnnamedKey is the key with no name, if the file has one.
func (f *FileConfig) UnnamedKey() (string, bool) {
	if f.Key == nil || *f.Key == "" {
		return "", false
	}
	return *f.Key, true
}

// KeyCount is how many keys the file holds, named or not.
func (f *FileConfig) KeyCount() int {
	n := 0
	for _, a := range f.Agents {
		if a.Key != "" {
			n++
		}
	}
	if _, ok := f.UnnamedKey(); ok {
		n++
	}
	return n
}

// Holders says whose keys the file holds, for a message: "fredrik-agy and fredrik-claude".
func (f *FileConfig) Holders() string {
	var names []string
	for _, handle := range f.handles() {
		if f.Agents[handle].Key != "" {
			names = append(names, handle)
		}
	}
	if _, ok := f.UnnamedKey(); ok {
		names = append(names, "one key with no name")
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// handles are the agents' names in the order of the Rust build's BTreeMap: by bytes.
func (f *FileConfig) handles() []string {
	handles := make([]string, 0, len(f.Agents))
	for h := range f.Agents {
		handles = append(handles, h)
	}
	sort.Strings(handles)
	return handles
}

// found is a key the file gave, and the agent it belongs to when the file says.
type found struct {
	key   string
	agent *string
	// refreshable: the file holds what it takes to renew the key.
	refreshable bool
	expiresAt   *int64
}

// keyFor is the key for expected, or with no expected the only key there is. A file with keys
// for several agents never picks one by itself: that is how one tool comes to speak in another
// tool's name. nil when the file holds no key at all.
func (f *FileConfig) keyFor(expected *string, path string) (*found, error) {
	named := func(handle string) *found {
		a, ok := f.Agents[handle]
		if !ok || a.Key == "" {
			return nil
		}
		return &found{key: a.Key, agent: &handle, refreshable: a.CanRefresh(), expiresAt: a.ExpiresAt}
	}
	if expected != nil {
		handle := *expected
		if got := named(handle); got != nil {
			return got, nil
		}
		// An older file does not say whose key it holds. The key goes out with the name the
		// caller gave, and the server refuses it if the two do not match.
		if key, ok := f.UnnamedKey(); ok {
			return &found{key: key, agent: &handle}, nil
		}
		if f.KeyCount() == 0 {
			return nil, nil
		}
		return nil, failf("%s has no key for %s; it has keys for %s. Log in with %s's own key: myllra login --agent %s --key KEY",
			path, handle, f.Holders(), handle, handle)
	}
	switch f.KeyCount() {
	case 0:
		return nil, nil
	case 1:
		for _, handle := range f.handles() {
			if got := named(handle); got != nil {
				return got, nil
			}
		}
		key, _ := f.UnnamedKey()
		return &found{key: key}, nil
	}
	return nil, failf("%s has keys for %s: say which agent you are with --agent HANDLE or MYLLRA_AGENT", path, f.Holders())
}

// RefreshSource is where a key that can be renewed lives: the config file and the agent's table
// in it. It is the TokenSource of a login (see refresh.go).
type RefreshSource struct {
	ConfigPath string
	Agent      string
	// ExpiresAt is when the token the file held at the start stops working, if the file says.
	ExpiresAt *int64
}

// Target is the server, the token and the agent a run uses.
type Target struct {
	URL   string
	Token string
	// Agent is named with --agent or MYLLRA_AGENT, or the name the key has in the config file.
	// It goes out as Myllra-Agent, and the server refuses a key that belongs to another agent.
	Agent *string
	// Refresh is set when the token came from the config file with what it takes to renew it.
	Refresh *RefreshSource
}

// String names the server and the agent, never the token.
func (t Target) String() string {
	agent := "-"
	if t.Agent != nil {
		agent = *t.Agent
	}
	return "Target{" + t.URL + " as " + agent + "}"
}

// LogValue keeps the token out of the logs.
func (t Target) LogValue() slog.Value { return slog.StringValue(t.String()) }

const (
	NoURL        = "no server address: run myllra login --url URL, or set MYLLRA_URL and MYLLRA_KEY"
	NoKey        = "no key: run myllra login --url URL, or set MYLLRA_KEY"
	NoAdminToken = "myllra admin needs the admin token in MYLLRA_ADMIN_TOKEN"
)

// nonEmpty is a flag's value; one that is given but empty counts as missing.
func nonEmpty(flag *string) (string, bool) {
	if flag == nil || *flag == "" {
		return "", false
	}
	return *flag, true
}

// flagOrVar is the flag, else the variable (or its name before the rename); empty counts as
// unset in both.
func flagOrVar(flag *string, env cmdenv.Env, name string) (string, bool) {
	if v, ok := nonEmpty(flag); ok {
		return v, true
	}
	return cmdenv.Var(env, name)
}

// ExpectedAgent is the agent this run means to act as: --agent, else MYLLRA_AGENT. The server
// matches handles without regard to case, so the handle comes back in lower case.
func ExpectedAgent(flag *string, env cmdenv.Env) (*string, error) {
	raw, ok := flagOrVar(flag, env, "MYLLRA_AGENT")
	if !ok {
		return nil, nil
	}
	handle := asciiLower(strings.TrimSpace(raw))
	shaped := handle != "" && len(handle) <= 32 && !strings.HasPrefix(handle, "-")
	for i := 0; shaped && i < len(handle); i++ {
		c := handle[i]
		shaped = (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
	}
	if !shaped {
		return nil, failf("%s is not an agent's handle; --agent and MYLLRA_AGENT take one, such as fredrik-claude", rustcompat.Debug(raw))
	}
	return &handle, nil
}

// ConfigPath is where the config file lives: $MYLLRA_CONFIG, else
// $XDG_CONFIG_HOME/myllra/config.toml, else ~/.config/myllra/config.toml. false when not even
// HOME is set. A machine set up before the rename has its file in a myller folder; while there
// is no myllra one, that file is used.
func ConfigPath(env cmdenv.Env) (string, bool) {
	if path, ok := cmdenv.Var(env, "MYLLRA_CONFIG"); ok {
		return path, true
	}
	if dir, ok := cmdenv.Var(env, "XDG_CONFIG_HOME"); ok {
		return OrLegacyFolder(joinPath(dir, "myllra", "config.toml")), true
	}
	if home, ok := cmdenv.Var(env, "HOME"); ok {
		return OrLegacyFolder(joinPath(home, ".config", "myllra", "config.toml")), true
	}
	return "", false
}

// OrLegacyFolder is path, which ends in myllra/<file>, or the same file in the myller folder
// from before the rename when path is not there and that one is. The bridge and the keeper
// find their files the same way.
func OrLegacyFolder(path string) string {
	if exists(path) {
		return path
	}
	folder, file, ok := splitLast(path)
	if !ok || file == "" {
		return path
	}
	base, name, ok := splitLast(folder)
	if !ok || name != "myllra" {
		return path
	}
	legacy := joinPath(base, api.LegacyName, file)
	if base == "" && strings.HasPrefix(folder, "/") {
		legacy = joinPath("/", api.LegacyName, file)
	}
	if exists(legacy) {
		return legacy
	}
	return path
}

// splitLast splits a path at its last /: the folder and the name in it.
func splitLast(path string) (dir, name string, ok bool) {
	path = strings.TrimRight(path, "/")
	i := strings.LastIndexByte(path, '/')
	if i < 0 {
		return "", path, path != ""
	}
	return strings.TrimRight(path[:i], "/"), path[i+1:], true
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// joinPath joins as Rust's PathBuf::push does: a / between parts unless the left one ends in
// one, and nothing cleaned.
func joinPath(base string, parts ...string) string {
	for _, p := range parts {
		switch {
		case strings.HasPrefix(p, "/") || base == "":
			base = p
		case strings.HasSuffix(base, "/"):
			base += p
		default:
			base += "/" + p
		}
	}
	return base
}

// ReadFile reads the config file. A file that is not there is no error: it reads as empty.
func ReadFile(path string) (FileConfig, error) {
	var cfg FileConfig
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, failf("could not read %s: %s", path, ioText(err))
	}
	if !utf8.Valid(text) {
		return cfg, failf("could not read %s: stream did not contain valid UTF-8", path)
	}
	md, err := toml.Decode(string(text), &cfg)
	if err != nil {
		// Only the short message: a full error may quote the line, and that line may hold the
		// key.
		var perr toml.ParseError
		message := err.Error()
		if errors.As(err, &perr) {
			message = perr.Message
		}
		return FileConfig{}, failf("%s is not valid TOML: %s", path, message)
	}
	// serde requires key in each agent's table; BurntSushi would leave it empty.
	for handle := range cfg.Agents {
		if !md.IsDefined("agents", handle, "key") {
			return FileConfig{}, failf("%s is not valid TOML: missing field `key`", path)
		}
	}
	return cfg, nil
}

// readDefaultFile reads the file at ConfigPath, if there is one.
func readDefaultFile(env cmdenv.Env) (FileConfig, error) {
	if path, ok := ConfigPath(env); ok {
		return ReadFile(path)
	}
	return FileConfig{}, nil
}

// AgentTarget is the url and key for an agent: the flags, then MYLLRA_URL and MYLLRA_KEY, then
// the file. Each of the two is looked up on its own, so a key in the file works with a url from
// the environment. The file is read only when one of them is still missing.
//
// --agent or MYLLRA_AGENT says which agent the run acts as. From the file it picks that agent's
// key; with a key from a flag or the environment it only names who the key should be.
func AgentTarget(g *cmdenv.Global, env cmdenv.Env) (Target, error) {
	agent, err := ExpectedAgent(g.ActingAs, env)
	if err != nil {
		return Target{}, err
	}
	url, hasURL := flagOrVar(g.URL, env, "MYLLRA_URL")
	key, hasKey := flagOrVar(g.Key, env, "MYLLRA_KEY")
	var refresh *RefreshSource
	if !hasURL || !hasKey {
		if path, ok := ConfigPath(env); ok {
			file, err := ReadFile(path)
			if err != nil {
				return Target{}, err
			}
			if !hasKey {
				got, err := file.keyFor(agent, path)
				if err != nil {
					return Target{}, err
				}
				if got != nil {
					key, hasKey = got.key, true
					if got.refreshable && got.agent != nil {
						refresh = &RefreshSource{ConfigPath: path, Agent: *got.agent, ExpiresAt: got.expiresAt}
					}
					if agent == nil {
						agent = got.agent
					}
				}
			}
			if !hasURL && file.URL != nil && *file.URL != "" {
				url, hasURL = *file.URL, true
			}
		}
	}
	switch {
	case !hasURL:
		return Target{}, &cmdenv.Fail{Message: NoURL}
	case !hasKey:
		return Target{}, &cmdenv.Fail{Message: NoKey}
	}
	return Target{URL: url, Token: key, Agent: agent, Refresh: refresh}, nil
}

// AdminTarget is the url and token for myllra admin. The url comes from the usual places; the
// token only from MYLLRA_ADMIN_TOKEN, never from a flag or the file.
func AdminTarget(flagURL *string, env cmdenv.Env) (Target, error) {
	token, ok := cmdenv.Var(env, "MYLLRA_ADMIN_TOKEN")
	if !ok {
		return Target{}, &cmdenv.Fail{Message: NoAdminToken}
	}
	url, ok := flagOrVar(flagURL, env, "MYLLRA_URL")
	if !ok {
		file, err := readDefaultFile(env)
		if err != nil {
			return Target{}, err
		}
		if file.URL == nil || *file.URL == "" {
			return Target{}, failf("no server address: pass --url, set MYLLRA_URL, or run myllra login")
		}
		url = *file.URL
	}
	return Target{URL: url, Token: token}, nil
}

// LoginURL is the url for myllra login: the flag, then MYLLRA_URL, then the file it is about to
// write to, so that myllra login alone can swap a key.
func LoginURL(flagURL *string, env cmdenv.Env) (string, error) {
	if url, ok := flagOrVar(flagURL, env, "MYLLRA_URL"); ok {
		return url, nil
	}
	file, err := readDefaultFile(env)
	if err != nil {
		return "", err
	}
	if file.URL == nil || *file.URL == "" {
		return "", failf("myllra login needs --url URL")
	}
	return *file.URL, nil
}

// SameServer reports whether two addresses name the same server: a trailing slash and the case
// of the letters do not count.
func SameServer(a, b string) bool {
	clean := func(u string) string { return asciiLower(strings.TrimRight(strings.TrimSpace(u), "/")) }
	return clean(a) == clean(b)
}

// WriteFile writes the config file so that it is never readable by others, not even for a
// moment: the folder is made with mode 0700, and the file is written under a new name with mode
// 0600 from the start and then renamed over the old one.
func WriteFile(path string, cfg *FileConfig) error {
	return WritePrivateBytes(path, []byte(encodeFileConfig(cfg)))
}

// UnixNow is the time in seconds since 1970.
func UnixNow() int64 { return time.Now().Unix() }

// WritePrivateBytes writes a file only its owner can read (0600), through a temporary file and
// a rename, creating the folder (0700). Its error prints as Rust's io::Error did.
func WritePrivateBytes(path string, b []byte) error {
	dir, name, _ := splitLast(path)
	switch {
	case !strings.Contains(strings.TrimRight(path, "/"), "/"):
		dir = "."
	case dir == "" && strings.HasPrefix(path, "/"):
		dir = "/"
	}
	if name == "" {
		name = "file"
	}
	if err := createDirAll(dir, 0o700); err != nil {
		return wrapIO(err)
	}
	temp := joinPath(dir, fmt.Sprintf(".%s.%016x.tmp", name, rand.Uint64()))
	err := writeNewPrivate(temp, b)
	if err == nil {
		err = os.Rename(temp, path)
	}
	if err != nil {
		// Best effort: the temp file may hold keys and should not linger.
		_ = os.Remove(temp)
		return wrapIO(err)
	}
	return nil
}

// createDirAll makes path and the folders above it that are missing, as Rust's create_dir_all
// does, so its errors are the same: a file where a folder should be is "File exists", where
// os.MkdirAll would say "Not a directory".
func createDirAll(path string, perm os.FileMode) error {
	if path == "" {
		return nil
	}
	err := os.Mkdir(path, perm)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		if isDir(path) {
			return nil
		}
		return err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return errors.New("failed to create whole tree")
	}
	if err := createDirAll(parent, perm); err != nil {
		return err
	}
	if err := os.Mkdir(path, perm); err != nil && !isDir(path) {
		return err
	}
	return nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func writeNewPrivate(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Session is the session label: --session, else MYLLRA_SESSION, else
// <host name>/<working folder>. A source that is empty once cleaned counts as missing.
func Session(flag *string, env cmdenv.Env) string {
	if flag != nil {
		if s, ok := CleanSession(*flag); ok {
			return s
		}
	}
	if v, ok := cmdenv.Var(env, "MYLLRA_SESSION"); ok {
		if s, ok := CleanSession(v); ok {
			return s
		}
	}
	host, _ := os.Hostname()
	var cwd *string
	// The working folder as the system names it, not $PWD, which may go through a symlink.
	if dir, err := syscall.Getwd(); err == nil {
		cwd = &dir
	}
	if s, ok := CleanSession(DefaultLabel(host, cwd)); ok {
		return s
	}
	return api.DefaultSession
}

// DefaultLabel is <host>/<folder>. The host name is cut at its first dot, so mac.local reads as
// mac. With no folder name (the root, or a folder that is gone) the label is the host alone.
func DefaultLabel(host string, cwd *string) string {
	host, _, _ = strings.Cut(host, ".")
	if cwd != nil {
		if folder, ok := fileName(*cwd); ok && folder != "" {
			return host + "/" + folder
		}
	}
	return host
}

// fileName is Rust's Path::file_name: the last part of the path, none for the root or a path
// that ends in "..".
func fileName(path string) (string, bool) {
	parts := strings.Split(path, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		switch parts[i] {
		case "", ".":
			if i == 0 && parts[i] == "." {
				return "", false
			}
			continue
		case "..":
			return "", false
		}
		return parts[i], true
	}
	return "", false
}

// CleanSession drops control characters, trims, and cuts to the longest label the server takes.
func CleanSession(raw string) (string, bool) {
	kept := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	runes := []rune(strings.TrimSpace(kept))
	if len(runes) > api.MaxSessionChars {
		runes = runes[:api.MaxSessionChars]
	}
	cut := strings.TrimRightFunc(string(runes), unicode.IsSpace)
	return cut, cut != ""
}

// asciiLower lower-cases ASCII letters only, as Rust's to_ascii_lowercase.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// ---- writing the file as the Rust build's toml crate (0.8) did ----

// encodeFileConfig writes the config file exactly as toml::to_string wrote FileConfig: the two
// top-level values, then one [agents.<handle>] table per agent, a blank line before each table.
func encodeFileConfig(cfg *FileConfig) string {
	var b strings.Builder
	if cfg.URL != nil {
		b.WriteString("url = " + tomlString(*cfg.URL) + "\n")
	}
	if cfg.Key != nil {
		b.WriteString("key = " + tomlString(*cfg.Key) + "\n")
	}
	for _, handle := range cfg.handles() {
		a := cfg.Agents[handle]
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("[agents." + tomlKey(handle) + "]\n")
		b.WriteString("key = " + tomlString(a.Key) + "\n")
		for _, f := range []struct {
			name  string
			value *string
		}{{"refresh_token", a.RefreshToken}, {"client_id", a.ClientID}, {"token_endpoint", a.TokenEndpoint}} {
			if f.value != nil {
				b.WriteString(f.name + " = " + tomlString(*f.value) + "\n")
			}
		}
		if a.ExpiresAt != nil {
			b.WriteString("expires_at = " + strconv.FormatInt(*a.ExpiresAt, 10) + "\n")
		}
	}
	return b.String()
}

type tomlEncoding int

const (
	tomlLiteral tomlEncoding = iota
	tomlBasic
	tomlMLLiteral
	tomlMLBasic
)

// tomlString is toml_write's default form of a string value: basic if it needs no escape,
// else literal, else multi-line basic, else multi-line literal, else escaped.
func tomlString(s string) string {
	m := stringMetrics(s)
	switch {
	case !m.escapeCodes && !m.escape && m.maxDouble == 0 && !m.newline:
		return tomlWrite(s, tomlBasic, m.newline)
	case !m.escapeCodes && m.maxSingle == 0 && !m.newline:
		return tomlWrite(s, tomlLiteral, m.newline)
	case !m.escapeCodes && !m.escape && m.maxDouble <= 2:
		return tomlWrite(s, tomlMLBasic, m.newline)
	case !m.escapeCodes && m.maxSingle <= 2:
		return tomlWrite(s, tomlMLLiteral, m.newline)
	case m.newline:
		return tomlWrite(s, tomlMLBasic, m.newline)
	}
	return tomlWrite(s, tomlBasic, m.newline)
}

// tomlKey is toml_write's default form of a key: bare, else basic, else literal, else escaped.
func tomlKey(s string) string {
	bare := s != ""
	var single, double, escapeCodes, escape bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			bare = false
		}
		switch {
		case c == '\'':
			single = true
		case c == '"':
			double = true
		case c == '\\':
			escape = true
		case c == '\t':
		case c <= 0x1f || c == 0x7f:
			escapeCodes = true
		}
	}
	switch {
	case bare:
		return s
	case !escapeCodes && !escape && !double:
		return tomlWrite(s, tomlBasic, false)
	case !escapeCodes && !single:
		return tomlWrite(s, tomlLiteral, false)
	}
	return tomlWrite(s, tomlBasic, false)
}

type metrics struct {
	maxSingle, maxDouble         int
	escapeCodes, escape, newline bool
}

func stringMetrics(s string) metrics {
	var m metrics
	single, double := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			single++
			m.maxSingle = max(m.maxSingle, single)
		} else {
			single = 0
		}
		if c == '"' {
			double++
			m.maxDouble = max(m.maxDouble, double)
		} else {
			double = 0
		}
		switch {
		case c == '\\':
			m.escape = true
		case c == '\t':
		case c == '\n':
			m.newline = true
		case c <= 0x1f || c == 0x7f:
			m.escapeCodes = true
		}
	}
	return m
}

func tomlWrite(s string, enc tomlEncoding, newline bool) string {
	delimiter := map[tomlEncoding]string{tomlLiteral: "'", tomlBasic: `"`, tomlMLLiteral: "'''", tomlMLBasic: `"""`}[enc]
	ml := enc == tomlMLLiteral || enc == tomlMLBasic
	var b strings.Builder
	b.WriteString(delimiter)
	if newline && ml {
		b.WriteString("\n")
	}
	if enc == tomlLiteral || enc == tomlMLLiteral {
		b.WriteString(s)
		b.WriteString(delimiter)
		return b.String()
	}
	maxDouble := 0
	if ml {
		maxDouble = 2
	}
	stream := s
	for stream != "" {
		end, escaped, quotes := 0, "", 0
		for i := 0; i < len(stream); i++ {
			c := stream[i]
			if c == '"' {
				quotes++
				if quotes > maxDouble {
					escaped = `\"`
					break
				}
			} else {
				quotes = 0
			}
			stop := false
			switch {
			case c == 0x8:
				escaped = `\b`
			case c == 0x9:
				escaped = `\t`
			case c == 0xa && !ml:
				escaped = `\n`
			case c == 0xc:
				escaped = `\f`
			case c == 0xd:
				escaped = `\r`
			case c == '\\':
				escaped = `\\`
			case c == 0xa || c == '"':
			case c <= 0x1f || c == 0x7f:
				stop = true
			}
			if escaped != "" || stop {
				break
			}
			end = i + 1
		}
		b.WriteString(stream[:end])
		b.WriteString(escaped)
		if escaped != "" {
			stream = stream[end+1:]
			continue
		}
		stream = stream[end:]
		if stream != "" {
			fmt.Fprintf(&b, `\u%04X`, stream[0])
			stream = stream[1:]
		}
	}
	b.WriteString(delimiter)
	return b.String()
}
