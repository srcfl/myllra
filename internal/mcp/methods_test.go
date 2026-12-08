package mcp

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/version"
)

// params is a JSON literal as params, as parseMessage would hand them on.
func params(t *testing.T, text string) jsonx.Value {
	t.Helper()
	if text == "" {
		return jsonx.Null()
	}
	v, err := jsonx.Parse([]byte(text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return v
}

func callMethod(t *testing.T, name, text string) (jsonx.Value, *RPCError) {
	t.Helper()
	var got any
	var err *RPCError
	ported(t, func() { got, err = answer(context.Background(), exchange{}, name, params(t, text)) })
	if err != nil {
		return jsonx.Null(), err
	}
	return asValue(t, got), nil
}

// methods.rs: initialize_answers_with_a_version_tools_and_instructions
func TestInitializeAnswersWithAVersionToolsAndInstructions(t *testing.T) {
	got, err := callMethod(t, "initialize",
		`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := got.Get("protocolVersion").AsString(); v != "2025-06-18" {
		t.Errorf("protocolVersion %v", got.Get("protocolVersion"))
	}
	want := `{"prompts":{"listChanged":false},"resources":{"listChanged":false,"subscribe":true},"tools":{"listChanged":false}}`
	if capabilities := jsonOf(t, got.Get("capabilities")); capabilities != want {
		t.Errorf("capabilities %s", capabilities)
	}
	if name, _ := got.Get("serverInfo").Get("name").AsString(); name != "myllra" {
		t.Errorf("serverInfo %v", got.Get("serverInfo"))
	}
	if v, _ := got.Get("serverInfo").Get("version").AsString(); v != version.Version {
		t.Errorf("serverInfo %v", got.Get("serverInfo"))
	}
	if instructions, _ := got.Get("instructions").AsString(); instructions != Instructions {
		t.Error("the instructions differ")
	}
}

// methods.rs: initialize_offers_the_newest_version_to_a_client_it_does_not_know
func TestInitializeOffersTheNewestVersionToAClientItDoesNotKnow(t *testing.T) {
	got, err := callMethod(t, "initialize", `{"protocolVersion":"2030-01-01"}`)
	if v, _ := got.Get("protocolVersion").AsString(); err != nil || v != "2025-11-25" {
		t.Errorf("%v %v", got, err)
	}
}

// methods.rs: initialize_needs_a_protocol_version
func TestInitializeNeedsAProtocolVersion(t *testing.T) {
	for _, text := range []string{"", `{}`, `{"protocolVersion":2025}`, `["2025-06-18"]`} {
		_, err := callMethod(t, "initialize", text)
		if err == nil || err.Code != InvalidParams || !strings.Contains(err.Message, "protocolVersion") {
			t.Errorf("%s: %+v", text, err)
		}
	}
}

// methods.rs: tools_list_lists_the_fifteen_tools
func TestToolsListListsTheFifteenTools(t *testing.T) {
	got, err := callMethod(t, "tools/list", "")
	if err != nil {
		t.Fatal(err)
	}
	list, _ := got.Get("tools").AsArray()
	var names []string
	for _, tool := range list {
		name, _ := tool.Get("name").AsString()
		names = append(names, name)
		if d, _ := tool.Get("description").AsString(); d == "" {
			t.Errorf("%s has no description", name)
		}
		if kind, _ := tool.Get("inputSchema").Get("type").AsString(); kind != "object" {
			t.Errorf("%s: inputSchema %v", name, tool.Get("inputSchema"))
		}
		if _, isObject := tool.Get("annotations").AsObject(); !isObject {
			t.Errorf("%s: annotations %v", name, tool.Get("annotations"))
		}
	}
	want := "who post read wait claim release done follow channel skill route agent gate lease person_agents"
	if strings.Join(names, " ") != want {
		t.Errorf("%q", names)
	}
	if _, err := callMethod(t, "tools/list", `{"cursor":"x"}`); err != nil {
		t.Error(err)
	}
	if _, err := callMethod(t, "tools/list", `[]`); err == nil || err.Code != InvalidParams {
		t.Errorf("%+v", err)
	}
}

func readCallOf(t *testing.T, text string) (Call, *RPCError) {
	t.Helper()
	var call Call
	var err *RPCError
	ported(t, func() { call, err = readCall(params(t, text)) })
	return call, err
}

// methods.rs: tools_call_needs_a_known_tool_and_object_arguments
func TestToolsCallNeedsAKnownToolAndObjectArguments(t *testing.T) {
	for _, text := range []string{"", `{"arguments":{}}`, `{"name":5}`, `["who",{}]`, `{"name":"who","arguments":"{}"}`} {
		if _, err := readCallOf(t, text); err == nil || err.Code != InvalidParams {
			t.Errorf("%s: %+v", text, err)
		}
	}
	_, err := readCallOf(t, `{"name":"shout","arguments":{}}`)
	if err == nil || err.Code != InvalidParams || !strings.Contains(err.Message, `"shout"`) ||
		!strings.Contains(err.Message, "who, post, read, wait, claim, release, done, follow, channel, skill") {
		t.Errorf("%+v", err)
	}
}

// methods.rs: tools_call_takes_missing_or_null_arguments_as_none
func TestToolsCallTakesMissingOrNullArgumentsAsNone(t *testing.T) {
	var want Call
	ported(t, func() {
		who, _ := findTool("who")
		var err error
		if want, err = who.Parse(jsonx.Object(nil)); err != nil {
			t.Fatal(err)
		}
	})
	// Fields beside name and arguments, such as _meta, are fine.
	for _, text := range []string{`{"name":"who"}`, `{"name":"who","arguments":null}`, `{"name":"who","arguments":{},"_meta":{}}`} {
		got, err := readCallOf(t, text)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %#v %v, want %#v", text, got, err, want)
		}
	}
}

// methods.rs: bad_tool_arguments_are_not_a_json_rpc_error
func TestBadToolArgumentsAreNotAJSONRPCError(t *testing.T) {
	got, err := readCallOf(t, `{"name":"post","arguments":{"channel":"own"}}`)
	refused, isRefused := got.(refusedArguments)
	if err != nil || !isRefused || !strings.Contains(refused.message, "missing field `text`") {
		t.Fatalf("%#v %v", got, err)
	}
	// It runs to a tool error and touches nothing: no Service is needed.
	result := asValue(t, got.Run(context.Background(), nil, nil))
	if isError, _ := result.Get("isError").AsBool(); !isError {
		t.Errorf("%v", result)
	}
}

func TestAnUnknownMethodNamesEveryMethodThereIs(t *testing.T) {
	_, err := callMethod(t, "no/such/method", "{}")
	want := `This server has no method "no/such/method"; it answers initialize, ping, tools/list, ` +
		`tools/call, resources/list, resources/templates/list, resources/read, resources/subscribe, ` +
		`resources/unsubscribe, prompts/list and prompts/get.`
	if err == nil || err.Code != MethodNotFound || err.Message != want {
		t.Errorf("%+v", err)
	}
	seen := map[string]bool{}
	for _, m := range methodTable {
		if seen[m.name] {
			t.Errorf("%s twice", m.name)
		}
		seen[m.name] = true
	}
	if !seen[methodInitialize] {
		t.Error("no initialize")
	}
}

func TestInWordsJoinsWithAnAnd(t *testing.T) {
	for want, names := range map[string][]string{
		"":              nil,
		"a":             {"a"},
		"a and b":       {"a", "b"},
		"a, b and c":    {"a", "b", "c"},
		"a, b, c and d": {"a", "b", "c", "d"},
	} {
		if got := inWords(names); got != want {
			t.Errorf("%q: %q", names, got)
		}
	}
}

func TestPingAnswersAnEmptyObjectWhateverItsParams(t *testing.T) {
	for _, text := range []string{"", `{}`, `[1]`, `{"x":1}`} {
		got, err := callMethod(t, "ping", text)
		if err != nil || jsonOf(t, got) != "{}" {
			t.Errorf("%s: %v %v", text, got, err)
		}
	}
}
