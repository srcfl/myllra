package keeper

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/envfile"
	"github.com/srcfl/myllra/internal/svcunit"
)

const testSecret = "sk-ant-oat01-must-never-show"

func starterConfig(t *testing.T) Config {
	t.Helper()
	return mustParse(t, StarterTOML())
}

// service.rs the_keeper_runs_keeper_run_with_its_config_and_no_token
func TestTheKeeperRunsKeeperRunWithItsConfigAndNoToken(t *testing.T) {
	env := envOf(map[string]string{
		"HOME":          "/Users/k",
		"PATH":          "/usr/bin:/custom/bin",
		"MYLLRA_CONFIG": "/Users/k/.config/myllra/config.toml",
		// In the shell that installs it, but never in the service file.
		ClaudeToken: testSecret,
	})
	cfg := starterConfig(t)
	ported(t, func() {
		if err := svcunit.ValidateLabel(DefaultLabel()); err != nil {
			t.Fatal(err)
		}
		spec, err := serviceSpec(env, DefaultLabel(), "/Users/k/.config/myllra/keeper & co.toml", &cfg)
		if err != nil {
			t.Fatal(err)
		}
		if spec.LogDir != "/Users/k/.local/state/myllra" || spec.LogName != "keeper" || spec.Description != "Myllra keeper" {
			t.Fatalf("%+v", spec)
		}
		if strings.Join(spec.Args, "|") != "keeper|run|--config|/Users/k/.config/myllra/keeper & co.toml" {
			t.Fatalf("%q", spec.Args)
		}

		plist := svcunit.RenderLaunchdPlist(&spec)
		for _, want := range []string{
			"<string>" + DefaultLabel() + "</string>",
			"    <string>keeper</string>\n    <string>run</string>\n    <string>--config</string>\n    <string>/Users/k/.config/myllra/keeper &amp; co.toml</string>\n",
			"/Users/k/.local/state/myllra/keeper.stderr.log",
			"<key>MYLLRA_CONFIG</key>",
			"/custom/bin",
		} {
			if !strings.Contains(plist, want) {
				t.Errorf("no %q in\n%s", want, plist)
			}
		}
		unit := svcunit.RenderSystemdUnit(&spec)
		for _, want := range []string{
			"\"keeper\" \"run\" \"--config\" \"/Users/k/.config/myllra/keeper & co.toml\"\n",
			"Description=Myllra keeper (",
			"Restart=on-failure",
		} {
			if !strings.Contains(unit, want) {
				t.Errorf("no %q in\n%s", want, unit)
			}
		}
		for _, text := range []string{plist, unit} {
			if strings.Contains(text, testSecret) || strings.Contains(text, ClaudeToken) {
				t.Errorf("the token got into\n%s", text)
			}
		}
	})
}

func TestTheLabelsAreTheRustOnes(t *testing.T) {
	if got := DefaultLabel(); got != "myllra-keeper" && got != "dev.sourceful.myllra.keeper" {
		t.Fatal(got)
	}
}

// service.rs the_template_gives_the_worker_nothing_until_it_is_filled_in
func TestTheTemplateGivesTheWorkerNothingUntilItIsFilledIn(t *testing.T) {
	if EnvFileTemplate() != readTestdata(t, "env_file_template.txt") {
		t.Fatalf("%q", EnvFileTemplate())
	}
	if !strings.Contains(EnvFileTemplate(), "claude setup-token") {
		t.Fatal(EnvFileTemplate())
	}
	for _, line := range strings.Split(EnvFileTemplate(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			t.Fatalf("%q is no comment", line)
		}
	}
	ported(t, func() {
		vars, err := envfile.Parse(EnvFileTemplate())
		if err != nil || len(vars.Names()) != 0 {
			t.Fatalf("%v %v", vars, err)
		}
		filled := strings.Replace(EnvFileTemplate(), "# "+ClaudeToken+"=", ClaudeToken+"="+testSecret, 1)
		vars, err = envfile.Parse(filled)
		if err != nil || strings.Join(vars.Names(), ",") != ClaudeToken {
			t.Fatalf("%v %v", vars, err)
		}
	})
}

// service.rs the_login_warning_reads_the_env_file_and_not_the_shell
func TestTheLoginWarningReadsTheEnvFileAndNotTheShell(t *testing.T) {
	home := t.TempDir()
	env := envOf(map[string]string{"HOME": home, ClaudeToken: testSecret})
	cfg := starterConfig(t)
	ported(t, func() {
		path, ok := cfg.EnvFilePath(env)
		if !ok || path != filepath.Join(home, ".config/myllra/keeper.env") {
			t.Fatal(path)
		}

		if warning, ok := LoginWarning(&cfg, env); !ok || !strings.Contains(warning, "does not exist") {
			t.Fatal(warning)
		}

		if wrote, err := prepareEnvFile(path); !wrote || err != nil {
			t.Fatal(wrote, err)
		}
		if wrote, err := prepareEnvFile(path); wrote || err != nil {
			t.Fatal("an existing file stays", err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal(info, err)
		}
		if warning, ok := LoginWarning(&cfg, env); !ok ||
			warning != path+" has no CLAUDE_CODE_OAUTH_TOKEN yet: run `claude setup-token` and put the token there as "+
				"CLAUDE_CODE_OAUTH_TOKEN=...; the keeper reads the file for each piece of work, so it needs no restart" {
			t.Fatal(warning)
		}

		if err := os.WriteFile(path, []byte(ClaudeToken+"="+testSecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if warning, ok := LoginWarning(&cfg, env); ok {
			t.Fatal(warning)
		}

		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		warning, ok := LoginWarning(&cfg, env)
		if !ok || !strings.Contains(warning, "chmod 600") || strings.Contains(warning, testSecret) {
			t.Fatal(warning)
		}
	})

	// An exec worker needs no Claude login, and no worker needs nothing.
	exec := mustParse(t, "agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"/bin/true\"]")
	if warning, ok := LoginWarning(&exec, env); ok {
		t.Fatal(warning)
	}
	bare := mustParse(t, `agent = "k"`)
	if warning, ok := LoginWarning(&bare, env); ok {
		t.Fatal(warning)
	}
	noFile := mustParse(t, "agent = \"k\"\n[worker]\nadapter = \"claude\"")
	if warning, ok := LoginWarning(&noFile, env); !ok ||
		warning != "the claude worker has no CLAUDE_CODE_OAUTH_TOKEN under a service: set [worker] env_file in keeper.toml "+
			"to a file of mode 0600 and put the token from `claude setup-token` there" {
		t.Fatal(warning)
	}
}
