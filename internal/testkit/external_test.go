package testkit_test

import (
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// Each field of server.Config must reach myllra serve, or a test that sets it would check a
// server that never got it. The Rust harness had the compiler see to that, by destructuring the
// config; here every field in turn is set to something other than its default, and the
// environment must change.
func TestEveryConfigFieldGoesThroughTheEnvironment(t *testing.T) {
	base := server.DefaultConfig()
	before := testkit.ToEnv(base)
	typ := reflect.TypeOf(base)
	for i := range typ.NumField() {
		field := typ.Field(i)
		cfg := base
		v := reflect.ValueOf(&cfg).Elem().Field(i)
		text := "set-by-the-test"
		switch {
		case field.Type == reflect.TypeOf(netip.AddrPort{}):
			v.Set(reflect.ValueOf(netip.MustParseAddrPort("127.0.0.2:4321")))
		case field.Type.Kind() == reflect.String:
			v.SetString(text)
		case field.Type.Kind() == reflect.Bool:
			v.SetBool(!v.Bool())
		case field.Type.Kind() == reflect.Int || field.Type.Kind() == reflect.Int64 || field.Type.Kind() == reflect.Uint64 ||
			field.Type.Kind() == reflect.Uint32:
			if v.CanInt() {
				v.SetInt(v.Int() + 7)
			} else {
				v.SetUint(v.Uint() + 7)
			}
		case field.Type == reflect.TypeOf((*string)(nil)):
			v.Set(reflect.ValueOf(&text))
		case field.Type == reflect.TypeOf((*uint32)(nil)):
			n := uint32(7)
			v.Set(reflect.ValueOf(&n))
		case field.Type == reflect.TypeOf([]string(nil)):
			v.Set(reflect.ValueOf([]string{"a.example"}))
		default:
			t.Fatalf("server.Config.%s is a %s, which this test does not know how to set", field.Name, field.Type)
		}
		if after := testkit.ToEnv(cfg); slices.Equal(after, before) {
			t.Errorf("server.Config.%s does not reach the environment: add it to toEnv", field.Name)
		}
	}
}

// What a test server starts with comes back the same through the environment; what myllra serve
// would read differently is named, without its value.
func TestTheEnvironmentNamesWhatDoesNotSurviveIt(t *testing.T) {
	token := strings.Repeat("x", 48)
	cfg := server.DefaultConfig()
	cfg.DatabaseURL = "postgres://myllra:myllra@127.0.0.1:5432/myllra_0123456789abcdef_test"
	cfg.Bind = netip.MustParseAddrPort("127.0.0.1:4321")
	cfg.AdminToken = &token
	cfg.PublicURL = testkit.PublicURL
	cfg.WebhooksLocal = true
	cfg.GoogleAutoProvision = false
	env := testkit.ToEnv(cfg)
	back, err := server.FromLookup(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if again := testkit.ToEnv(back); !slices.Equal(again, env) {
		t.Fatalf("%v", testkit.NamesThatDiffer(env, again))
	}

	cfg.PublicURL += "/"
	cfg.AllowedOrigins = []string{"https://claude.ai/"}
	env = testkit.ToEnv(cfg)
	back, err = server.FromLookup(lookup(env))
	if err != nil {
		t.Fatal(err)
	}
	names := testkit.NamesThatDiffer(env, testkit.ToEnv(back))
	if !slices.Equal(names, []string{"MYLLRA_ALLOWED_ORIGINS", "MYLLRA_PUBLIC_URL"}) {
		t.Fatalf("%v", names)
	}
}

func lookup(env [][2]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		for _, kv := range env {
			if kv[0] == name {
				return kv[1], true
			}
		}
		return "", false
	}
}

// With MYLLRA_TEST_BIN set, the server is that binary as myllra serve, in a process of its own;
// here it is this module's own build. It answers at the same URL after a restart, and stops on
// SIGTERM with exit 0.
func TestAServerInAProcessOfItsOwn(t *testing.T) {
	t.Setenv(testkit.TestBin, testkit.Binary(t))
	srv := testkit.Start(t)
	srv.Anon().Get(t, "/healthz").Expect(t, http.StatusOK)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fredrik.Get(t, "me").Expect(t, http.StatusOK)
	srv.Restart(t)
	fredrik.Get(t, "me").Expect(t, http.StatusOK)
	srv.Shutdown(t)
	if _, err := http.Get(srv.URL + "/healthz"); err == nil {
		t.Fatal("the server still answers after its shutdown")
	}
}
