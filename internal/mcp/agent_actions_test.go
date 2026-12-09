package mcp

import (
	"testing"
)

// The agent tool's actions that came after the Rust build, which its recorded cases do not
// cover: what each makes of its arguments, and what it refuses.
func TestTheAgentToolsNewerActionsTakeTheirArguments(t *testing.T) {
	for _, c := range []struct {
		args, want string
	}{
		{`{"action": "update", "handle": "h", "name": "N", "kind": ""}`,
			`{"handle":"h","op":"UpdateOwnedAgent","req":{"kind":"","name":"N"}}`},
		{`{"action": "update", "handle": "h", "description": "d"}`,
			`{"handle":"h","op":"UpdateOwnedAgent","req":{"description":"d"}}`},
		{`{"action": "remove", "handle": "h"}`, `{"handle":"h","op":"RemoveOwnedAgent"}`},
		{`{"action": "set_default", "handle": "h"}`, `{"handle":"h","op":"SetOwnedDefaultAgent"}`},
		{`{"action": "rename", "handle": "h", "new_handle": "g"}`, `{"handle":"h","op":"RenameOwnedAgent","req":{"handle":"g"}}`},
	} {
		call, err := builders["agent"](t, []byte(c.args))
		if err != nil {
			t.Errorf("%s: %v", c.args, err)
			continue
		}
		if got := describe(t, call); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.args, got, c.want)
		}
	}
	for _, c := range []struct {
		args, want string
	}{
		{`{"action": "update"}`, "update needs a handle."},
		{`{"action": "update", "handle": "h"}`, "update needs a name, a kind or a description."},
		{`{"action": "update", "handle": "h", "name": "N", "scopes": [], "key_id": 1}`, "`update` does not take scopes, key_id."},
		{`{"action": "remove"}`, "remove needs a handle."},
		{`{"action": "remove", "handle": "h", "name": "N"}`, "`remove` does not take name."},
		{`{"action": "set_default"}`, "set_default needs a handle."},
		{`{"action": "set_default", "handle": "h", "key_id": 1}`, "`set_default` does not take key_id."},
		{`{"action": "rename", "handle": "h"}`, "rename needs a new_handle."},
		{`{"action": "rename", "new_handle": "g"}`, "rename needs a handle."},
		{`{"action": "rename", "handle": "h", "new_handle": "g", "name": "N"}`, "`rename` does not take name."},
		{`{"action": "list", "new_handle": "g"}`, "`list` does not take new_handle."},
	} {
		if _, err := builders["agent"](t, []byte(c.args)); err == nil || err.Error() != c.want {
			t.Errorf("%s: got %v, want %q", c.args, err, c.want)
		}
	}
}
