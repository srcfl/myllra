package keeper

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/bridge"
)

func mustParse(t *testing.T, text string) Config {
	t.Helper()
	cfg, err := ParseConfig(text)
	if err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	return cfg
}

// config.rs the_starter_parses_and_validates
func TestTheStarterParsesAndValidates(t *testing.T) {
	cfg := mustParse(t, StarterTOML())
	if cfg.Agent != "myllra-keeper" || cfg.Escalation() != "@fredrik" {
		t.Fatalf("%+v", cfg)
	}
	route, ok := cfg.WorkerRoute()
	if !ok || route.Adapter != bridge.AdapterClaude || route.Lifecycle != bridge.LifecycleEphemeral {
		t.Fatalf("%+v", route)
	}
	ported(t, func() {
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		if !route.RunsOneProcessPerMessage() || route.TimeoutSecondsOrDefault() != 3600 {
			t.Fatalf("%+v", route)
		}
		path, ok := cfg.EnvFilePath(envOf(map[string]string{"HOME": "/home/k"}))
		if !ok || path != "/home/k/.config/myllra/keeper.env" {
			t.Fatalf("%q", path)
		}
	})
}

func TestTheStarterIsTheRustOne(t *testing.T) {
	if StarterTOML() != readTestdata(t, "starter.toml") {
		t.Fatal("the starter differs from the Rust build's")
	}
}

func TestTheStarterReadsWhatItSays(t *testing.T) {
	cfg := mustParse(t, StarterTOML())
	if cfg.Session != "keeper" || cfg.Channel != "general" || cfg.URL != nil || cfg.StateFile != nil {
		t.Fatalf("%+v", cfg)
	}
	if c := cfg.CI; c == nil || c.Repo != "srcfl/myllra" || c.Branch != "main" || c.Workflow != "ci.yml" ||
		c.Every != "1m" || c.GhBin != nil || c.MaxTries != 2 {
		t.Fatalf("%+v", cfg.CI)
	}
	if h := cfg.Health; h == nil || h.URL != "https://myller.launch.sourceful.dev/healthz" || h.Every != "30s" ||
		h.DownAfter != 2 || h.AlertCommand != nil {
		t.Fatalf("%+v", cfg.Health)
	}
	if a := cfg.Asks; a == nil || a.Every != "1m" || a.TakeAfter != "10m" || a.StaleAfter == nil || *a.StaleAfter != "2h" {
		t.Fatalf("%+v", cfg.Asks)
	}
	if cfg.Routing.Every != "1h" || cfg.Gate.Every != "2m" || cfg.Digest.Every != "24h" {
		t.Fatalf("%+v %+v %+v", cfg.Routing, cfg.Gate, cfg.Digest)
	}
	w := cfg.Worker
	if w == nil || *w.Worktree != "~/repositories/myllra-keeper" || *w.TimeoutSeconds != 3600 || *w.MaxConcurrent != 1 ||
		strings.Join(w.AllowedTools, ",") != "Bash,Read,Edit,Write,Grep,Glob" || *w.EnvFile != "~/.config/myllra/keeper.env" ||
		w.Workdir != nil || w.Command != nil {
		t.Fatalf("%+v", w)
	}
}

// config.rs a_bare_config_watches_nothing_and_takes_defaults
func TestABareConfigWatchesNothingAndTakesDefaults(t *testing.T) {
	cfg := mustParse(t, `agent = "k"`)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Session != "keeper" || cfg.Channel != "general" {
		t.Fatalf("%+v", cfg)
	}
	if _, ok := cfg.WorkerRoute(); cfg.CI != nil || ok {
		t.Fatalf("%+v", cfg)
	}
	if _, ok := cfg.EnvFilePath(envOf(nil)); ok {
		t.Fatal("an env_file without [worker]")
	}
	if cfg.Escalation() != "" {
		t.Fatalf("%q", cfg.Escalation())
	}
}

func TestEmptySectionsTakeTheirDefaults(t *testing.T) {
	cfg := mustParse(t, "agent = \"k\"\n[ci]\nrepo = \"a/b\"\n[health]\nurl = \"http://x\"\n[asks]\n[routing]\n[gate]\n[digest]\n[worker]\nadapter = \"claude\"")
	if *cfg.CI != (CIConfig{Repo: "a/b", Branch: "main", Workflow: "ci.yml", Every: "1m", MaxTries: 2}) ||
		cfg.Health.Every != "30s" || cfg.Health.DownAfter != 2 ||
		*cfg.Asks != (AsksConfig{Every: "1m", TakeAfter: "10m"}) ||
		cfg.Routing.Every != "1h" || cfg.Gate.Every != "2m" || cfg.Digest.Every != "24h" {
		t.Fatalf("%+v", cfg)
	}
	route, _ := cfg.WorkerRoute()
	if *route.MaxConcurrent != 1 || *route.TimeoutSeconds != 3600 || route.Name != "keeper" || !route.OnlyAsks ||
		route.AutoClaim || route.Worktree != nil {
		t.Fatalf("%+v", route)
	}
	if cfg.Escalation() != "" {
		t.Fatal(cfg.Escalation())
	}
	cfg.EscalateTo = []string{"fredrik", "@@viktor"}
	if cfg.Escalation() != "@fredrik @viktor" {
		t.Fatal(cfg.Escalation())
	}
}

// config.rs mistakes_stop_it_before_it_starts
func TestMistakesStopItBeforeItStarts(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"agent = \"Bad Name\"", "not a handle"},
		{"agent = \"k\"\n[ci]\nrepo = \"myllra\"", "owner/name"},
		{"agent = \"k\"\n[health]\nurl = \"ftp://x\"", "http"},
		{"agent = \"k\"\n[health]\nurl = \"http://x\"\ndown_after = 0", "at least 1"},
		{"agent = \"k\"\n[asks]\ntake_after = \"soon\"", "take_after"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"", "command"},
		{"agent = \"k\"\n[worker]\nadapter = \"herdr\"", "herdr"},
		{"agent = \"k\"\nescalate_to = [\"Fred Rik\"]", "escalate_to"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			cfg := mustParse(t, tc.text)
			ported(t, func() {
				if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%v", err)
				}
			})
		})
	}
	// An unknown key is a typo, not something to skip.
	if _, err := ParseConfig("agent = \"k\"\nchanel = \"x\""); err == nil {
		t.Fatal("chanel was taken")
	}
}

// What the Rust build said for each mistake that its checks catch (myllra keeper status).
func TestValidationSaysWhatTheRustBuildSaid(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"agent = \"k\\u0001\"", `agent "k\u{1}" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"k\\u00e9\"", `agent "ké" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"\\u0301x\"", `agent "\u{301}x" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"k\\u200b\"", `agent "k\u{200b}" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"k\\t\\n\\\\\\\"'\"", `agent "k\t\n\\\"'" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"-k\"", `agent "-k" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"\"", `agent "" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"" + strings.Repeat("a", 33) + "\"", `agent "` + strings.Repeat("a", 33) + `" is not a handle: a-z, 0-9 and '-', at most 32`},
		{"agent = \"k\"\nsession = \"   \"", "session must be 1 to 60 characters"},
		{"agent = \"k\"\nsession = \"" + strings.Repeat("a", 61) + "\"", "session must be 1 to 60 characters"},
		{"agent = \"k\"\nsession = \"" + strings.Repeat("é", 31) + "\"", "session must be 1 to 60 characters"},
		{"agent = \"k\"\nchannel = \"\"", "channel cannot be empty"},
		{"agent = \"k\"\nescalate_to = [\"@fred\", \"Bad One\"]", `escalate_to: "Bad One" is not a handle`},
		{"agent = \"k\"\n[ci]\nrepo = \"a/ \"", `[ci] repo "a/ " must be owner/name`},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nbranch = \" \"", "[ci] branch and workflow cannot be empty"},
		{"agent = \"k\"\n[health]\nurl = \"http://x\"\ndown_after = 0\nevery = \"0s\"", "[health] every: duration must be at least 1s"},
		{"agent = \"k\"\n[asks]\nevery = \"5\"\ntake_after = \"0\"", "[asks] take_after: duration must be at least 1s"},
		{"agent = \"k\"\n[digest]\nevery = \"1x\"", `[digest] every: invalid duration "1x"; use e.g. 30s, 30m, 2h, 1d`},
		{"agent = \"k\"\n[gate]\nevery = \"\"", "[gate] every: duration cannot be empty"},
		{"agent = \"k\"\n[routing]\nevery = \"99999999999999999999d\"", `[routing] every: invalid duration "99999999999999999999d"; use e.g. 30s, 30m, 2h, 1d`},
		{"agent = \"k\"\n[routing]\nevery = \"999999999999999999d\"", `[routing] every: duration "999999999999999999d" is too large`},
		{"agent = \"k\"\n[worker]\nadapter = \"herdr\"\nworktree = \"x\"", `[worker] adapter "herdr" hands work to a pane that keeps running; use claude, antigravity or exec`},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = []", `[worker] uses adapter = "exec" and needs a non-empty command array`},
		{"agent = \"k\"\nworker = [\"exec\"]", `[worker] uses adapter = "exec" and needs a non-empty command array`},
		{"agent = \"k\"\n[worker]\nadapter = { exec = [] }", `[worker] uses adapter = "exec" and needs a non-empty command array`},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\nworktree = \"/r\"\nworkdir = \"/w\"", "[worker] sets both worktree and workdir; the worktree is the working folder, so drop workdir"},
		{"agent = \"k\"\n[worker]\nadapter = \"claude\"\nworktree = \" \"", "[worker] worktree must name a git repository"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\nmax_concurrent = 0", "[worker] max_concurrent must be 1..=32 (got 0)"},
		{"agent = \"k\"\n[worker]\nadapter = \"claude\"\nmax_concurrent = 9223372036854775807", "[worker] max_concurrent must be 1..=32 (got 9223372036854775807)"},
		{"agent = \"k\"\n[worker]\nadapter = \"claude\"\ntimeout_seconds = 0", "[worker] timeout_seconds must be 5..=3600 (got 0)"},
		{"agent = \"k\"\n[worker]\nadapter = \"claude\"\ntimeout_seconds = 100000", "[worker] timeout_seconds must be 5..=3600 (got 100000)"},
		// What passes.
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\ntimeout_seconds = 5", ""},
		{"agent = \"k\"\n[worker]\nadapter = \"antigravity\"", ""},
		{"agent = \"k\"\nurl = \"http://x\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 0", ""},
		{"agent = \"k\"\n[health]\nurl = \"http://x\"\nalert_command = []", ""},
		{"agent = \"k\"\n[asks]\n[routing]\n[gate]\n[digest]", ""},
		{"agent = \"k\"\nci = [\"a/b\"]", ""},
		{"agent = \"k\"\nci = [\"a/b\", \"main\", \"ci.yml\", \"1m\", \"gh\", 2, \"extra\"]", ""},
		{"agent = \"k\"\nworker = [{ claude = {} }]", ""},
		{"agent = \"k\"\nasks = []\nrouting = [\"1m\", 5]", ""},
	} {
		t.Run(tc.text, func(t *testing.T) {
			cfg := mustParse(t, tc.text)
			ported(t, func() {
				err := cfg.Validate()
				switch {
				case tc.want == "" && err != nil:
					t.Fatal(err)
				case tc.want != "" && (err == nil || err.Error() != tc.want):
					t.Fatalf("\n got %v\nwant %s", err, tc.want)
				}
			})
		})
	}
}

// What serde and the toml crate said for each mistake in the file, as the Rust build printed
// it after "<path> is not valid: ".
func TestTOMLMistakesGetTheRustWords(t *testing.T) {
	const topFields = "`agent`, `session`, `channel`, `escalate_to`, `url`, `state_file`, `ci`, `health`, `asks`, `routing`, `gate`, `digest`, `worker`"
	const ciFields = "`repo`, `branch`, `workflow`, `every`, `gh_bin`, `max_tries`"
	const variants = "`exec`, `claude`, `herdr`, `antigravity`"
	for _, tc := range []struct{ text, want string }{
		{"agent = \"k\"\nchanel = \"x\"", "unknown field `chanel`, expected one of " + topFields},
		{"chanel = \"x\"\nagent = [1]", "unknown field `chanel`, expected one of " + topFields},
		{"agent = \"k\"\nagent2 = 1\nagent3 = 2", "unknown field `agent2`, expected one of " + topFields},
		{"agent = \"k\"\nescalate_to = []\nescalate_to2 = []", "unknown field `escalate_to2`, expected one of " + topFields},
		{"agent = \"k\"\n[foo]\nbar = 1", "unknown field `foo`, expected one of " + topFields},
		{"agent = \"k\"\nurl = \"x\"\nurl2 = 1\n[ci]\nrepo=\"a/b\"", "unknown field `url2`, expected one of " + topFields},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nbrnch = \"x\"", "unknown field `brnch`, expected one of " + ciFields},
		{"agent = \"k\"\n\n[ci]\nrepo = \"a/b\"\n[ci.x]\ny = 1", "unknown field `x`, expected one of " + ciFields},
		{"agent = \"k\"\n[ci.x]\ny = 1", "unknown field `x`, expected one of " + ciFields},
		{"agent = \"k\"\n[ci.x]\ny = 1\n[ci]\nrepo = 1", "unknown field `x`, expected one of " + ciFields},
		{"agent = \"k\"\nci.repo = \"a/b\"\nci.zz = 1", "unknown field `zz`, expected one of " + ciFields},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 5\nmax_tries2 = 1\n[ci.extra]", "unknown field `max_tries2`, expected one of " + ciFields},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\n[ci.a.b]\n[ci.a]\n", "unknown field `a`, expected one of " + ciFields},
		{"agent = \"k\"\nci = { repo = \"a/b\", bad = 1 }", "unknown field `bad`, expected one of " + ciFields},
		{"[ci]\nrepo = \"a/b\"\nzz = 1", "unknown field `zz`, expected one of " + ciFields},
		{"agent = \"k\"\nci = 1979-05-27", "unknown field `$__toml_private_datetime`, expected one of " + ciFields},
		{"session = \"x\"", "missing field `agent`"},
		{"agent = \"k\"\n[ci]", "missing field `repo`"},
		{"agent = \"k\"\nci = {}", "missing field `repo`"},
		{"agent = \"k\"\n[worker]\ncommand = [\"x\"]", "missing field `adapter`"},
		{"[ci]\nrepo = 5", "invalid type: integer `5`, expected a string"},
		{"agent = 5", "invalid type: integer `5`, expected a string"},
		{"agent = 0x1F", "invalid type: integer `31`, expected a string"},
		{"agent = true", "invalid type: boolean `true`, expected a string"},
		{"agent = 1.5", "invalid type: floating point `1.5`, expected a string"},
		{"agent = inf", "invalid type: floating point `inf`, expected a string"},
		{"agent = -inf", "invalid type: floating point `-inf`, expected a string"},
		{"agent = nan", "invalid type: floating point `NaN`, expected a string"},
		{"agent = 1e10", "invalid type: floating point `10000000000.0`, expected a string"},
		{"agent = 1e100", "invalid type: floating point `1" + strings.Repeat("0", 100) + ".0`, expected a string"},
		{"agent = 0.1", "invalid type: floating point `0.1`, expected a string"},
		{"agent = -0.0", "invalid type: floating point `-0.0`, expected a string"},
		{"agent = 1979-05-27", "invalid type: map, expected a string"},
		{"agent = [1]\nchanel = \"x\"", "invalid type: sequence, expected a string"},
		{"agent = 'k\"q'\nsession = 1", "invalid type: integer `1`, expected a string"},
		{"agent = \"k\"\nurl = { a = 1 }", "invalid type: map, expected a string"},
		{"agent = \"k\"\n[asks]\nstale_after = 5", "invalid type: integer `5`, expected a string"},
		{"agent = \"k\"\n[ci.repo]\n", "invalid type: map, expected a string"},
		{"agent = \"k\"\n[[ci]]\nrepo = \"a/b\"", "invalid type: map, expected a string"},
		{"agent = \"k\"\n[[ci]]\nrepo = \"a/b\"\n[[ci]]\nrepo = \"c/d\"", "invalid type: map, expected a string"},
		{"agent = \"k\"\nci = [1]", "invalid type: integer `1`, expected a string"},
		{"agent = \"k\"\nci = [\"a/b\", \"main\", \"ci.yml\", \"1m\", \"gh\", \"x\"]", `invalid type: string "x", expected u32`},
		{"agent = \"k\"\nci = [\"a/b\", \"main\", \"ci.yml\", \"1m\", 5]", "invalid type: integer `5`, expected a string"},
		{"agent = \"k\"\nci = []", "invalid length 0, expected struct CiConfig with 6 elements"},
		{"agent = \"k\"\nhealth = []", "invalid length 0, expected struct HealthConfig with 4 elements"},
		{"agent = \"k\"\nworker = []", "invalid length 0, expected struct WorkerConfig with 11 elements"},
		{"agent = \"k\"\nrouting = [1]", "invalid type: integer `1`, expected a string"},
		{"agent = \"k\"\nci = 5", "invalid type: integer `5`, expected struct CiConfig"},
		{"agent = \"k\"\nci = \"x\"", `invalid type: string "x", expected struct CiConfig`},
		{"agent = \"k\"\nci = true", "invalid type: boolean `true`, expected struct CiConfig"},
		{"agent = \"k\"\nworker = 5", "invalid type: integer `5`, expected struct WorkerConfig"},
		{"agent = \"k\"\nescalate_to = \"fredrik\"", `invalid type: string "fredrik", expected a sequence`},
		{"agent = \"k\"\nescalate_to = { a = 1 }", "invalid type: map, expected a sequence"},
		{"agent = \"k\"\nescalate_to = 1979-05-27", "invalid type: map, expected a sequence"},
		{"agent = \"k\"\nescalate_to = [1]", "invalid type: integer `1`, expected a string"},
		{"agent = \"k\"\nescalate_to = [1, \"x\"]", "invalid type: integer `1`, expected a string"},
		{"agent = \"k\"\nescalate_to = [\"x\", [1]]", "invalid type: sequence, expected a string"},
		{"agent = \"k\"\nescalate_to = [[]]", "invalid type: sequence, expected a string"},
		{"agent = \"k\"\nescalate_to = [{a=1}]", "invalid type: map, expected a string"},
		{"agent = \"k\"\n[health]\nalert_command = \"x\"\nurl = \"http://x\"", `invalid type: string "x", expected a sequence`},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = \"x\"", `invalid type: string "x", expected a sequence`},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = -1", "invalid value: integer `-1`, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 4294967296", "invalid value: integer `4294967296`, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 9223372036854775807", "invalid value: integer `9223372036854775807`, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = -9223372036854775808", "invalid value: integer `-9223372036854775808`, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = \"x\"", `invalid type: string "x", expected u32`},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 1979-05-27", "invalid type: map, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 07:32:00", "invalid type: map, expected u32"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nmax_tries = 1979-05-27T07:32:00Z", "invalid type: map, expected u32"},
		{"agent = \"k\"\n[health]\nurl = \"http://x\"\ndown_after = 1.0", "invalid type: floating point `1.0`, expected u32"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\ntimeout_seconds = -5", "invalid value: integer `-5`, expected u64"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\nmax_concurrent = -1", "invalid value: integer `-1`, expected usize"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\nmax_concurrent = 1.5", "invalid type: floating point `1.5`, expected usize"},
		{"agent = \"k\"\n[worker]\nadapter = \"foo\"", "unknown variant `foo`, expected one of " + variants},
		{"agent = \"k\"\n[worker]\nadapter = \"Claude\"", "unknown variant `Claude`, expected one of " + variants},
		{"agent = \"k\"\n[worker]\nadapter = { a = 1 }", "unknown variant `a`, expected one of " + variants},
		{"agent = \"k\"\n[worker]\nadapter = { foo = {} }", "unknown variant `foo`, expected one of " + variants},
		{"agent = \"k\"\n[worker]\nadapter = 5", "wanted string or table"},
		{"agent = \"k\"\n[worker]\nadapter = true", "wanted string or table"},
		{"agent = \"k\"\n[worker]\nadapter = 1.5", "wanted string or table"},
		{"agent = \"k\"\n[worker]\nadapter = 1979-05-27", "wanted string or table"},
		{"agent = \"k\"\n[worker]\nadapter = [\"exec\"]", "wanted string or table"},
		{"agent = \"k\"\n[worker]\nadapter = {}", "wanted exactly 1 element, found 0 elements"},
		{"agent = \"k\"\n[worker]\nadapter = { exec = 1, claude = 2 }", "wanted exactly 1 element, more than 1 element"},
		{"agent = \"k\"\n[worker]\nadapter = { exec = 1 }", "expected table, found integer"},
		{"agent = \"k\"\n[worker]\nadapter = { exec = \"x\" }", "expected table, found string"},
		{"agent = \"k\"\n[worker]\nadapter = { exec = { a = 1 } }", "expected empty table"},
		{"agent = \"k\"\n[worker]\nadapter = { exec.a = {} }", "expected empty table"},
		{"agent = \"k\"\nagent = \"j\"", "duplicate key `agent` in document root"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\nrepo = \"c/d\"", "duplicate key `repo` in table `ci`"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\n[ci]\nbranch = \"x\"", "invalid table header\nduplicate key `ci` in document root"},
		{"agent = \"k\"\n[ci]\nrepo = \"a/b\"\n[ci.a]\nz=1\n[ci.a]\n", "invalid table header\nduplicate key `a` in table `ci`"},
		{"agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"x\"]\ntimeout_seconds = 18446744073709551615", "number too large to fit in target type"},
		{"x = -9223372036854775809", "number too small to fit in target type"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			ported(t, func() {
				_, err := ParseConfig(tc.text)
				if err == nil || err.Error() != tc.want {
					t.Fatalf("\n got %v\nwant %s", err, tc.want)
				}
			})
		})
	}
}

func TestTOMLReadsWhatSerdeAccepts(t *testing.T) {
	cfg := mustParse(t, "agent = \"k\"\nci = [\"a/b\", \"dev\"]\nworker = [{ claude = {} }, \"/w\"]")
	if cfg.CI.Repo != "a/b" || cfg.CI.Branch != "dev" || cfg.CI.Workflow != "ci.yml" || cfg.CI.MaxTries != 2 {
		t.Fatalf("%+v", cfg.CI)
	}
	if cfg.Worker.Adapter != bridge.AdapterClaude || *cfg.Worker.Worktree != "/w" {
		t.Fatalf("%+v", cfg.Worker)
	}
	cfg = mustParse(t, "agent = \"k\"\nurl = \"\"\n[worker]\nadapter = { \"exec\" = {} }\nmax_concurrent = 3\ntimeout_seconds = 60")
	if cfg.URL == nil || *cfg.URL != "" || cfg.Worker.Adapter != bridge.AdapterExec ||
		*cfg.Worker.MaxConcurrent != 3 || *cfg.Worker.TimeoutSeconds != 60 {
		t.Fatalf("%+v %+v", cfg, cfg.Worker)
	}
}

// config.rs paths_follow_the_flag_then_the_environment
func TestPathsFollowTheFlagThenTheEnvironment(t *testing.T) {
	env := envOf(map[string]string{"HOME": "/home/k", "XDG_CONFIG_HOME": "/xdg"})
	flag := "/f.toml"
	if p, _ := ConfigPath(&flag, env); p != "/f.toml" {
		t.Fatal(p)
	}
	if p, _ := ConfigPath(nil, env); p != "/xdg/myllra/keeper.toml" {
		t.Fatal(p)
	}
	cfg := mustParse(t, `agent = "k"`)
	if p, _ := cfg.StatePath(env); p != "/home/k/.local/state/myllra/keeper.json" {
		t.Fatal(p)
	}

	for _, tc := range []struct {
		vars       map[string]string
		config     string
		state      string
		configFail string
	}{
		{map[string]string{"MYLLRA_KEEPER_CONFIG": "/c/k.toml", "XDG_CONFIG_HOME": "/xdg", "HOME": "/h"}, "/c/k.toml", "/h/.local/state/myllra/keeper.json", ""},
		{map[string]string{"MYLLER_KEEPER_CONFIG": "/old/k.toml", "HOME": "/h/"}, "/old/k.toml", "/h/.local/state/myllra/keeper.json", ""},
		{map[string]string{"MYLLRA_KEEPER_CONFIG": "", "XDG_CONFIG_HOME": "/xdg/", "XDG_STATE_HOME": "/st/../st"}, "/xdg/myllra/keeper.toml", "/st/../st/myllra/keeper.json", ""},
		{map[string]string{}, "", "", "cannot tell where keeper.toml goes: pass --config or set MYLLRA_KEEPER_CONFIG or HOME"},
	} {
		env := envOf(tc.vars)
		got, err := ConfigPath(nil, env)
		if tc.configFail != "" {
			if err == nil || err.Error() != tc.configFail {
				t.Fatalf("%v: %q %v", tc.vars, got, err)
			}
			if _, err := cfg.StatePath(env); err == nil ||
				err.Error() != "cannot tell where keeper state goes: set state_file, XDG_STATE_HOME or HOME" {
				t.Fatalf("%v", err)
			}
			continue
		}
		if err != nil || got != tc.config {
			t.Fatalf("%v: %q %v", tc.vars, got, err)
		}
		if got, err := cfg.StatePath(env); err != nil || got != tc.state {
			t.Fatalf("%v: %q %v", tc.vars, got, err)
		}
	}

	ported(t, func() {
		cfg := mustParse(t, "agent = \"k\"\nstate_file = \"~/s/k.json\"\n[worker]\nadapter = \"claude\"\nenv_file = \"/e/k.env\"")
		if p, _ := cfg.StatePath(env); p != "/home/k/s/k.json" {
			t.Fatal(p)
		}
		if p, ok := cfg.EnvFilePath(env); !ok || p != "/e/k.env" {
			t.Fatal(p)
		}
	})
}

func TestLoadConfigSaysWhatIsWrong(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keeper.toml")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("agent = \"k\"\nchanel = \"x\"")
	if _, err := LoadConfig(path); err == nil || !strings.HasPrefix(err.Error(), path+" is not valid: unknown field `chanel`, expected one of `agent`") {
		t.Fatalf("%v", err)
	}
	write("agent = \"k\xff\"")
	if _, err := LoadConfig(path); err == nil ||
		err.Error() != "could not read "+path+": stream did not contain valid UTF-8 (run `myllra keeper init` to write one)" {
		t.Fatalf("%v", err)
	}
	write("agent = \"k\"\nchannel = \" \"")
	if _, err := LoadConfig(path); err == nil || err.Error() != "channel cannot be empty" {
		t.Fatalf("%v", err)
	}
	write("agent = \"k\"\nescalate_to = [\"@fredrik\"]")
	if cfg, err := LoadConfig(path); err != nil || cfg.Escalation() != "@fredrik" {
		t.Fatalf("%v", err)
	}
	ported(t, func() {
		missing := filepath.Join(dir, "missing.toml")
		_, err := LoadConfig(missing)
		if err == nil || err.Error() != "could not read "+missing+": No such file or directory (os error 2) (run `myllra keeper init` to write one)" {
			t.Fatalf("%v", err)
		}
	})
}

func TestPathsJoinAndSplitAsRustDoes(t *testing.T) {
	for _, tc := range [][2]string{
		{joinPath("/a", "b", "c"), "/a/b/c"},
		{joinPath("/a/", "b"), "/a/b"},
		{joinPath("a/../b", "c"), "a/../b/c"},
		{joinPath("/a", "/b"), "/b"},
		{joinPath("", "b"), "b"},
	} {
		if tc[0] != tc[1] {
			t.Errorf("%q, want %q", tc[0], tc[1])
		}
	}
	for _, tc := range []struct {
		path, dir string
		ok        bool
	}{
		{"/a/b/keeper.json", "/a/b", true},
		{"/keeper.json", "/", true},
		{"/a/b/", "/a", true},
		{"keeper.json", "", true},
		{"/", "", false},
		{"", "", false},
	} {
		if dir, ok := parentDir(tc.path); dir != tc.dir || ok != tc.ok {
			t.Errorf("%q: %q %v", tc.path, dir, ok)
		}
	}
}
