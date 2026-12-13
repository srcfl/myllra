package client

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

func envOf(pairs ...string) cmdenv.Env {
	m := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return func(name string) (string, bool) {
		v, ok := m[name]
		return v, ok
	}
}

func ptr[T any](v T) *T { return &v }

func message(err error) string {
	if err == nil {
		return ""
	}
	return failMessage(err)
}

func TestAConfigFileFromBeforeTheRenameIsUsedUntilANewOneExists(t *testing.T) {
	dir := t.TempDir()
	env := envOf("HOME", dir)
	newPath := filepath.Join(dir, ".config", "myllra", "config.toml")
	oldPath := filepath.Join(dir, ".config", "myller", "config.toml")
	if got, _ := ConfigPath(env); got != newPath {
		t.Fatal(got)
	}
	os.MkdirAll(filepath.Dir(oldPath), 0o700)
	os.WriteFile(oldPath, []byte("url = \"http://old\"\n"), 0o600)
	if got, _ := ConfigPath(env); got != oldPath {
		t.Fatal(got)
	}
	env = envOf("HOME", dir, "MYLLER_URL", "http://legacy-env")
	if got, _ := cmdenv.Var(env, "MYLLRA_URL"); got != "http://legacy-env" {
		t.Fatal(got)
	}
	os.MkdirAll(filepath.Dir(newPath), 0o700)
	os.WriteFile(newPath, []byte("url = \"http://new\"\n"), 0o600)
	if got, _ := ConfigPath(env); got != newPath {
		t.Fatal(got)
	}
}

func TestOrLegacyFolder(t *testing.T) {
	if got := OrLegacyFolder("/nowhere/myllra/state.json"); got != "/nowhere/myllra/state.json" {
		t.Fatal(got)
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "myller"), 0o700)
	os.WriteFile(filepath.Join(dir, "myller", "bridge.toml"), nil, 0o600)
	if got := OrLegacyFolder(dir + "/myllra/bridge.toml"); got != dir+"/myller/bridge.toml" {
		t.Fatal(got)
	}
	// Only a folder named myllra has an older name.
	if got := OrLegacyFolder(dir + "/other/bridge.toml"); got != dir+"/other/bridge.toml" {
		t.Fatal(got)
	}
}

func TestConfigPathPrefersMyllraConfigThenXDGThenHome(t *testing.T) {
	for _, tc := range []struct {
		env  cmdenv.Env
		want string
	}{
		{envOf("MYLLRA_CONFIG", "/a/myllra.toml", "XDG_CONFIG_HOME", "/x", "HOME", "/h"), "/a/myllra.toml"},
		{envOf("XDG_CONFIG_HOME", "/x", "HOME", "/h"), "/x/myllra/config.toml"},
		{envOf("XDG_CONFIG_HOME", "/x/", "HOME", "/h"), "/x/myllra/config.toml"},
		{envOf("HOME", "/h", "XDG_CONFIG_HOME", ""), "/h/.config/myllra/config.toml"},
		{envOf("MYLLER_CONFIG", "/old.toml"), "/old.toml"},
	} {
		if got, ok := ConfigPath(tc.env); !ok || got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	if _, ok := ConfigPath(envOf()); ok {
		t.Fatal("no HOME, no path")
	}
}

// fileEnv writes a config file with text and returns the environment that points at it.
func fileEnv(t *testing.T, text string, extra ...string) (cmdenv.Env, string) {
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return envOf(append([]string{"MYLLRA_CONFIG", path}, extra...)...), path
}

func target(t *testing.T, env cmdenv.Env, url, key, agent *string) (Target, string) {
	t.Helper()
	got, err := AgentTarget(&cmdenv.Global{URL: url, Key: key, ActingAs: agent}, env)
	return got, message(err)
}

const twoAgents = "url = \"http://file\"\n\n[agents.fredrik-agy]\nkey = \"agy-key\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n"

func TestFlagsBeatEnvironmentBeatsFile(t *testing.T) {
	env, path := fileEnv(t, "url = \"http://file\"\nkey = \"file-key\"\n", "MYLLRA_URL", "http://env", "MYLLRA_KEY", "env-key")
	got, _ := target(t, env, ptr("http://flag"), ptr("flag-key"), nil)
	if got.URL != "http://flag" || got.Token != "flag-key" {
		t.Fatal(got)
	}
	got, _ = target(t, env, nil, nil, nil)
	if got.URL != "http://env" || got.Token != "env-key" {
		t.Fatal(got)
	}
	got, _ = target(t, envOf("MYLLRA_CONFIG", path), nil, nil, nil)
	if got.URL != "http://file" || got.Token != "file-key" {
		t.Fatal(got)
	}
}

func TestOneNamedKeyIsUsedAndNamesTheAgent(t *testing.T) {
	env, _ := fileEnv(t, "url = \"http://file\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n")
	got, err := target(t, env, nil, nil, nil)
	if err != "" || got.Token != "claude-key" || got.Agent == nil || *got.Agent != "fredrik-claude" {
		t.Fatal(got, err)
	}
}

func TestSeveralKeysNeverPickOneByThemselves(t *testing.T) {
	env, path := fileEnv(t, twoAgents)
	_, err := target(t, env, nil, nil, nil)
	want := path + " has keys for fredrik-agy and fredrik-claude: say which agent you are with --agent HANDLE or MYLLRA_AGENT"
	if err != want {
		t.Fatal(err)
	}
}

func TestTheAgentFlagThenTheVariablePickTheKey(t *testing.T) {
	env, _ := fileEnv(t, twoAgents, "MYLLRA_AGENT", "fredrik-agy")
	got, _ := target(t, env, nil, nil, nil)
	if got.Token != "agy-key" || *got.Agent != "fredrik-agy" {
		t.Fatal(got)
	}
	// The flag wins, and case does not count.
	got, _ = target(t, env, nil, nil, ptr(" Fredrik-Claude "))
	if got.Token != "claude-key" || *got.Agent != "fredrik-claude" {
		t.Fatal(got)
	}
}

func TestAnAgentWithNoKeyHereIsAnErrorThatSaysWhoHasOne(t *testing.T) {
	env, path := fileEnv(t, twoAgents)
	_, err := target(t, env, nil, nil, ptr("tobias-claude"))
	want := path + " has no key for tobias-claude; it has keys for fredrik-agy and fredrik-claude. Log in with tobias-claude's own key: myllra login --agent tobias-claude --key KEY"
	if err != want {
		t.Fatal(err)
	}
}

func TestAKeyWithNoNameGoesOutUnderTheNameTheCallerGave(t *testing.T) {
	env, _ := fileEnv(t, "url = \"http://file\"\nkey = \"old-key\"\n")
	got, _ := target(t, env, nil, nil, nil)
	if got.Token != "old-key" || got.Agent != nil {
		t.Fatal(got)
	}
	got, _ = target(t, env, nil, nil, ptr("fredrik-claude"))
	if got.Token != "old-key" || *got.Agent != "fredrik-claude" {
		t.Fatal(got)
	}
}

func TestAKeyWithNoNameBesideANamedOneCountsAsAnotherAgent(t *testing.T) {
	env, _ := fileEnv(t, "url = \"http://file\"\nkey = \"old-key\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n")
	if _, err := target(t, env, nil, nil, nil); !strings.Contains(err, "fredrik-claude and one key with no name") {
		t.Fatal(err)
	}
	if got, _ := target(t, env, nil, nil, ptr("fredrik-claude")); got.Token != "claude-key" {
		t.Fatal(got)
	}
	// Any other name gets the key with no name; the server says whether that is right.
	got, _ := target(t, env, nil, nil, ptr("fredrik-agy"))
	if got.Token != "old-key" || *got.Agent != "fredrik-agy" {
		t.Fatal(got)
	}
}

func TestAKeyFromAFlagOrTheEnvironmentKeepsTheNameTheCallerGave(t *testing.T) {
	env, _ := fileEnv(t, twoAgents, "MYLLRA_KEY", "env-key")
	got, err := target(t, env, nil, nil, nil)
	if err != "" || got.Token != "env-key" || got.Agent != nil {
		t.Fatal(got, err)
	}
	got, _ = target(t, env, nil, ptr("flag-key"), ptr("fredrik-claude"))
	if got.Token != "flag-key" || *got.Agent != "fredrik-claude" {
		t.Fatal(got)
	}
}

func TestHandlesAreLoweredInASCIIOnly(t *testing.T) {
	if got := asciiLower("Fredrik-Claude-ÅÄÖ"); got != "fredrik-claude-ÅÄÖ" {
		t.Error(got)
	}
}

func TestAnAgentThatIsNoHandleIsRefused(t *testing.T) {
	none := envOf()
	if got, err := ExpectedAgent(nil, none); got != nil || err != nil {
		t.Fatal(got, err)
	}
	if got, err := ExpectedAgent(ptr(""), none); got != nil || err != nil {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"fredrik claude", "-x", "a/b", "é", strings.Repeat("a", 33)} {
		if _, err := ExpectedAgent(&bad, none); !strings.Contains(message(err), "not an agent's handle") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := ExpectedAgent(ptr("a\tb"), none); message(err) != `"a\tb" is not an agent's handle; --agent and MYLLRA_AGENT take one, such as fredrik-claude` {
		t.Fatal(err)
	}
	if got, _ := ExpectedAgent(nil, envOf("MYLLRA_AGENT", "Bot-1")); got == nil || *got != "bot-1" {
		t.Fatal(got)
	}
}

func TestHoldersReadsAsAList(t *testing.T) {
	var cfg FileConfig
	if cfg.Holders() != "" {
		t.Fatal(cfg.Holders())
	}
	cfg.Agents = map[string]AgentKey{"a": {Key: "k"}}
	if cfg.Holders() != "a" {
		t.Fatal(cfg.Holders())
	}
	cfg.Agents["b"] = AgentKey{Key: "k"}
	cfg.Key = ptr("old")
	if cfg.Holders() != "a, b and one key with no name" || cfg.KeyCount() != 3 {
		t.Fatal(cfg.Holders(), cfg.KeyCount())
	}
	// An entry with an empty key holds nothing.
	cfg.Agents["c"] = AgentKey{}
	if cfg.KeyCount() != 3 {
		t.Fatal(cfg.KeyCount())
	}
}

func TestEachValueFallsThroughOnItsOwn(t *testing.T) {
	env, _ := fileEnv(t, "url = \"http://file\"\nkey = \"file-key\"\n", "MYLLRA_URL", "http://env", "MYLLRA_KEY", "")
	got, _ := target(t, env, nil, nil, nil)
	if got.URL != "http://env" || got.Token != "file-key" {
		t.Fatal(got)
	}
	got, _ = target(t, env, ptr(""), ptr("flag-key"), nil)
	if got.URL != "http://env" || got.Token != "flag-key" {
		t.Fatal(got)
	}
}

func TestMissingValuesSayHowToSetThem(t *testing.T) {
	env := envOf("HOME", t.TempDir())
	if _, err := target(t, env, nil, nil, nil); err != NoURL {
		t.Fatal(err)
	}
	if _, err := target(t, env, ptr("http://x"), nil, nil); err != NoKey {
		t.Fatal(err)
	}
	if !strings.Contains(NoURL, "myllra login") || !strings.Contains(NoURL, "MYLLRA_URL") {
		t.Fatal(NoURL)
	}
}

func TestABrokenFileIsAnErrorThatDoesNotQuoteTheKey(t *testing.T) {
	env, path := fileEnv(t, "key = \"myllra_sk_secret\nurl = 1")
	_, err := target(t, env, nil, nil, nil)
	if !strings.HasPrefix(err, path+" is not valid TOML: ") || strings.Contains(err, "myllra_sk_secret") || strings.Contains(err, "\n") {
		t.Fatal(err)
	}
	// With both values given elsewhere the file is never read.
	env = envOf("MYLLRA_CONFIG", path, "MYLLRA_URL", "http://env", "MYLLRA_KEY", "k")
	if _, err := target(t, env, nil, nil, nil); err != "" {
		t.Fatal(err)
	}
	// An agent's table must hold a key, as serde required.
	env, path = fileEnv(t, "[agents.a]\nrefresh_token = \"r\"\n")
	if _, err := target(t, env, nil, nil, nil); err != path+" is not valid TOML: missing field `key`" {
		t.Fatal(err)
	}
	// A file that cannot be read says why, in Rust's words.
	dir := t.TempDir()
	if _, err := ReadFile(dir); message(err) != "could not read "+dir+": Is a directory (os error 21)" {
		t.Fatal(err)
	}
	if cfg, err := ReadFile(filepath.Join(dir, "missing.toml")); err != nil || !reflect.DeepEqual(cfg, FileConfig{}) {
		t.Fatal(cfg, err)
	}
}

func TestConfigDiagnosticsOmitInputEvenWhenTheParserQuotesIt(t *testing.T) {
	for name, input := range map[string]string{
		"duplicate field": "marker = 1\nmarker = 2",
		"bare value":      "[agents.alice]\nkey = 123marker",
		"wrong type":      "[agents.marker]\nkey = 42",
	} {
		t.Run(name, func(t *testing.T) {
			_, path := fileEnv(t, input)
			_, err := ReadFile(path)
			if err == nil || strings.Contains(err.Error(), "marker") {
				t.Fatal("expected a diagnostic without any config text")
			}
			if name != "wrong type" && !strings.Contains(err.Error(), "line 2") {
				t.Fatal("missing line number for a syntax error")
			}
			if !strings.HasPrefix(err.Error(), path+" is not valid TOML: ") {
				t.Fatal("missing config file location")
			}
		})
	}
}

func TestAdminTokenComesOnlyFromItsVariable(t *testing.T) {
	_, path := fileEnv(t, "url = \"http://file\"\nkey = \"agent-key\"\n")
	env := envOf("MYLLRA_CONFIG", path, "MYLLRA_KEY", "agent-key")
	if _, err := AdminTarget(nil, env); message(err) != NoAdminToken {
		t.Fatal(err)
	}
	env = envOf("MYLLRA_CONFIG", path, "MYLLRA_ADMIN_TOKEN", "admin")
	got, err := AdminTarget(nil, env)
	if err != nil || !reflect.DeepEqual(got, Target{URL: "http://file", URLFrom: path, Token: "admin"}) {
		t.Fatal(got, err)
	}
	if got, _ := AdminTarget(ptr("http://flag"), env); got.URL != "http://flag" {
		t.Fatal(got)
	}
	env = envOf("HOME", t.TempDir(), "MYLLRA_ADMIN_TOKEN", "admin")
	if _, err := AdminTarget(nil, env); message(err) != "no server address: pass --url, set MYLLRA_URL, or run myllra login" {
		t.Fatal(err)
	}
}

func TestAKeyFromABrowserSignInCanBeRenewedAndAPlainOneCannot(t *testing.T) {
	env, path := fileEnv(t, "url = \"http://file\"\n"+
		"[agents.fredrik-cli]\n"+
		"key = \"myllra_oa_x\"\n"+
		"refresh_token = \"myllra_or_y\"\n"+
		"client_id = \"c1\"\n"+
		"token_endpoint = \"http://file/oauth/token\"\n"+
		"expires_at = 1700000000\n"+
		"[agents.fredrik-claude]\n"+
		"key = \"myllra_sk_z\"\n")
	oauth, _ := target(t, env, nil, nil, ptr("fredrik-cli"))
	want := &RefreshSource{server: ptr("http://file"), ConfigPath: path, Agent: "fredrik-cli", ExpiresAt: ptr(int64(1700000000))}
	if oauth.Token != "myllra_oa_x" || !reflect.DeepEqual(oauth.Refresh, want) {
		t.Fatal(oauth.Refresh)
	}
	if plain, _ := target(t, env, nil, nil, ptr("fredrik-claude")); plain.Refresh != nil {
		t.Fatal(plain.Refresh)
	}
	// A key from the environment is never renewed behind the caller's back.
	env = envOf("MYLLRA_CONFIG", path, "MYLLRA_KEY", "myllra_oa_env")
	if fromEnv, _ := target(t, env, nil, nil, ptr("fredrik-cli")); fromEnv.Refresh != nil {
		t.Fatal(fromEnv.Refresh)
	}
	// Fields that are not written stay out of the file.
	text := encodeFileConfig(&FileConfig{Agents: map[string]AgentKey{"a": {Key: "k"}}})
	if strings.Contains(text, "refresh_token") {
		t.Fatal(text)
	}
}

func TestLoginURLFallsBackToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	env := envOf("MYLLRA_CONFIG", path)
	if _, err := LoginURL(nil, env); message(err) != "myllra login needs --url URL" {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte("url = \"http://file\"\n"), 0o600)
	if got, _ := LoginURL(nil, env); got != "http://file" {
		t.Fatal(got)
	}
	if got, _ := LoginURL(ptr("http://flag"), env); got != "http://flag" {
		t.Fatal(got)
	}
}

func TestWriteFileMakesAPrivateFolderAndFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deep", "myllra", "config.toml")
	cfg := FileConfig{
		URL:    ptr("http://x"),
		Key:    ptr("myllra_sk_abc"),
		Agents: map[string]AgentKey{"fredrik-claude": {Key: "myllra_sk_def"}},
	}
	if err := WriteFile(path, &cfg); err != nil {
		t.Fatal(err)
	}
	mode := func(p string) os.FileMode {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	if mode(path) != 0o600 || mode(filepath.Dir(path)) != 0o700 || mode(filepath.Dir(filepath.Dir(path))) != 0o700 {
		t.Fatal(mode(path), mode(filepath.Dir(path)))
	}
	if got, err := ReadFile(path); err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatal(got, err)
	}
	// An old file with a loose mode is replaced, not reused.
	os.Chmod(path, 0o644)
	if err := WriteFile(path, &cfg); err != nil {
		t.Fatal(err)
	}
	if mode(path) != 0o600 {
		t.Fatal(mode(path))
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatal(entries)
	}
	// A folder that cannot be made says why, as io::Error did, and leaves nothing behind.
	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, nil, 0o600)
	err := WriteFile(filepath.Join(blocker, "config.toml"), &cfg)
	if err == nil || err.Error() != "File exists (os error 17)" || !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
}

func TestSessionPrecedence(t *testing.T) {
	env := envOf("MYLLRA_SESSION", "from-env")
	if got := Session(ptr("from-flag"), env); got != "from-flag" {
		t.Fatal(got)
	}
	if got := Session(nil, env); got != "from-env" {
		t.Fatal(got)
	}
	// A flag that is empty once cleaned falls through.
	if got := Session(ptr("\x07"), env); got != "from-env" {
		t.Fatal(got)
	}
	host, _ := os.Hostname()
	short, _, _ := strings.Cut(host, ".")
	if got := Session(nil, envOf()); !strings.HasPrefix(got, short) {
		t.Fatal(got)
	}
}

func TestDefaultLabelIsHostAndFolder(t *testing.T) {
	for _, tc := range []struct {
		host string
		cwd  *string
		want string
	}{
		{"mac.local", ptr("/Users/f/myllra"), "mac/myllra"},
		{"box", ptr("/"), "box"},
		{"box", nil, "box"},
		{"box", ptr("/a/b/"), "box/b"},
		{"box", ptr("/a/b/."), "box/b"},
		{"box", ptr("/a/.."), "box"},
	} {
		if got := DefaultLabel(tc.host, tc.cwd); got != tc.want {
			t.Errorf("%q %v: %q", tc.host, tc.cwd, got)
		}
	}
}

func TestCleanSessionDropsControlsTrimsAndCuts(t *testing.T) {
	if got, _ := CleanSession("  a\tb\x1b[31mc\n "); got != "ab[31mc" {
		t.Fatal(got)
	}
	if _, ok := CleanSession(" \n\t "); ok {
		t.Fatal("blank")
	}
	if got, _ := CleanSession(strings.Repeat("é", 150)); utf8.RuneCountInString(got) != api.MaxSessionChars {
		t.Fatal(got)
	}
	if got, _ := CleanSession(strings.Repeat("a", 99) + "  x"); got != strings.Repeat("a", 99) {
		t.Fatal(got)
	}
}

func TestSameServer(t *testing.T) {
	if !SameServer(" HTTP://Myllra.example// ", "http://myllra.example") || SameServer("http://a", "http://b") {
		t.Fatal("SameServer")
	}
}

func TestSecretsStayOutOfPrintedValues(t *testing.T) {
	cfg := FileConfig{Key: ptr("myllra_sk_secret"), Agents: map[string]AgentKey{"a": {Key: "myllra_sk_secret2"}}}
	target := Target{URL: "http://x", Token: "myllra_sk_secret"}
	tokens := &OAuthTokens{AccessToken: "myllra_oa_secret"}
	for _, s := range []string{cfg.String(), target.String(), tokens.String(), cfg.Agents["a"].String(),
		cfg.LogValue().String(), target.LogValue().String()} {
		if strings.Contains(s, "secret") {
			t.Fatal(s)
		}
	}
}

// goldenConfig is a FileConfig as the golden file writes it.
type goldenConfig struct {
	URL    *string `json:"url"`
	Key    *string `json:"key"`
	Agents map[string]struct {
		Key           string  `json:"key"`
		RefreshToken  *string `json:"refresh_token"`
		ClientID      *string `json:"client_id"`
		TokenEndpoint *string `json:"token_endpoint"`
		ExpiresAt     *int64  `json:"expires_at"`
	} `json:"agents"`
}

// The file is written byte for byte as the Rust build's toml crate (0.8) wrote it; the goldens
// came from that crate. Each also reads back as it was.
func TestTheConfigFileIsWrittenAsTheRustBuildWroteIt(t *testing.T) {
	raw, err := os.ReadFile("testdata/toml_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Cfg  goldenConfig `json:"cfg"`
		Text string       `json:"text"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden) < 20 {
		t.Fatalf("%d goldens", len(golden))
	}
	dir := t.TempDir()
	for name, g := range golden {
		cfg := FileConfig{URL: g.Cfg.URL, Key: g.Cfg.Key}
		if g.Cfg.Agents != nil {
			cfg.Agents = map[string]AgentKey{}
			for handle, a := range g.Cfg.Agents {
				cfg.Agents[handle] = AgentKey{Key: a.Key, RefreshToken: a.RefreshToken, ClientID: a.ClientID, TokenEndpoint: a.TokenEndpoint, ExpiresAt: a.ExpiresAt}
			}
		}
		if got := encodeFileConfig(&cfg); got != g.Text {
			t.Errorf("%s:\n got %q\nwant %q", name, got, g.Text)
			continue
		}
		path := filepath.Join(dir, name+".toml")
		if err := WriteFile(path, &cfg); err != nil {
			t.Fatal(err)
		}
		back, err := ReadFile(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(cfg.Agents) == 0 {
			cfg.Agents = nil
		}
		if len(back.Agents) == 0 {
			back.Agents = nil
		}
		if !reflect.DeepEqual(back, cfg) {
			t.Errorf("%s: read back %+v, wrote %+v", name, back, cfg)
		}
	}
}

// A target says where its address came from, so that a note about another address says what to
// change.
func TestATargetSaysWhereItsAddressCameFrom(t *testing.T) {
	env, path := fileEnv(t, "url = \"http://file\"\nkey = \"k\"\n")
	if got, msg := target(t, env, nil, nil, nil); got.URLFrom != path || got.URL != "http://file" {
		t.Fatal(got, msg)
	}
	env, _ = fileEnv(t, "url = \"http://file\"\nkey = \"k\"\n", "MYLLRA_URL", "http://var")
	if got, msg := target(t, env, nil, nil, nil); got.URLFrom != URLFromEnv || got.URL != "http://var" {
		t.Fatal(got, msg)
	}
	if got, msg := target(t, env, ptr("http://flag"), nil, nil); got.URLFrom != URLFromFlag || got.URL != "http://flag" {
		t.Fatal(got, msg)
	}
}

func TestPrivateWriteDoesNotExtendALongFileName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("x", 240))
	if err := WritePrivateBytes(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateBytes(path, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if read(t, path) != "second" {
		t.Fatal("file was not replaced")
	}
	blocked := filepath.Join(dir, "folder")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if WritePrivateBytes(blocked, nil) == nil {
		t.Fatal("expected rename over a folder to fail")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatal("temporary file left behind")
	}
}
