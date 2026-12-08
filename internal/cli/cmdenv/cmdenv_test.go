package cmdenv

import (
	"bytes"
	"testing"
)

func TestEmitAndVar(t *testing.T) {
	var out bytes.Buffer
	r := &Run{Stdout: &out, Global: Global{JSON: true}}
	if _, err := r.ShowDone("ok\n"); err != nil || out.String() != "{}\n" {
		t.Fatal(out.String(), err)
	}
	out.Reset()
	_ = r.EmitJSON("{\"a\":1}\n\n")
	if out.String() != "{\"a\":1}\n" {
		t.Fatal(out.String())
	}
	env := func(n string) (string, bool) {
		v, ok := map[string]string{"MYLLRA_URL": "", "MYLLER_URL": "old"}[n]
		return v, ok
	}
	if v, ok := Var(env, "MYLLRA_URL"); !ok || v != "old" {
		t.Fatal(v)
	}
	if _, ok := Var(env, "MYLLRA_KEY"); ok {
		t.Fatal("unset")
	}
}
