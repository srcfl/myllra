package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jsonx"
)

func value(t *testing.T, text string) jsonx.Value {
	t.Helper()
	v, err := jsonx.Parse([]byte(text))
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return v
}

func mustFind(t *testing.T, name string) *Tool {
	t.Helper()
	tool, ok := findTool(name)
	if !ok {
		t.Fatalf("no tool %q", name)
	}
	return tool
}

func parse(t *testing.T, name, args string) (Call, error) {
	t.Helper()
	return mustFind(t, name).Parse(value(t, args))
}

func mustParse(t *testing.T, name, args string) Call {
	t.Helper()
	call, err := parse(t, name, args)
	if err != nil {
		t.Fatalf("%s %s: %v", name, args, err)
	}
	return call
}

func argsError(t *testing.T, name, args string) string {
	t.Helper()
	call, err := parse(t, name, args)
	if err == nil {
		t.Fatalf("%s %s: expected an argument error, got %#v", name, args, call)
	}
	return err.Error()
}

func ptr[T any](v T) *T { return &v }

// examples are argument sets each tool must take. Together they use every property in the
// tool's schema.
var examples = map[string][]string{
	"who": {`{}`, `{"skill": "printer"}`},
	"post": {
		`{"channel": "own", "text": "Deployed api 1.4."}`,
		`{"channel": "alarms", "text": "On it.", "to_person": "viktor", "intent": "testby", "reply_to": 412, "ask": false, "client_id": "req-1"}`,
		`{"channel": "legal", "text": "The signed terms.", "attachments": [12, 13]}`,
	},
	"read": {
		`{"channel": "general"}`,
		`{"channel": "general", "after": 10, "before": 90, "limit": 200, "query": "deploy", "author": "fredrik-claude"}`,
		`{"message_id": 412}`,
		`{"message_id": 412, "open": false}`,
		`{"open": true}`,
		`{"open": true, "channel": "alarms"}`,
	},
	"wait":    {`{}`, `{"timeout_seconds": 0}`, `{"timeout_seconds": 25}`},
	"claim":   {`{"message_id": 412}`, `{"message_id": 412, "ttl_minutes": 1}`, `{"message_id": 412, "ttl_minutes": 1440}`},
	"release": {`{"message_id": 412}`},
	"done":    {`{"message_id": 412, "text": "Cleared 40 GB of WAL."}`},
	"follow": {
		`{"channel": "alarms"}`,
		`{"channel": "alarms", "follow": false}`,
		`{"all": true}`,
		`{"all": true, "follow": false}`,
	},
	"channel": {`{"name": "infra"}`, `{"name": "sec-ops", "topic": "Security incidents", "restricted": true}`,
		`{"action": "create", "name": "infra"}`, `{"action": "list"}`, `{"action": "remove", "name": "infra"}`},
	"skill": {
		`{"name": "printer"}`,
		`{"name": "printer", "about": "HP LaserJet, floor 2", "remove": false}`,
		`{"name": "printer", "remove": true}`,
	},
	"route": {
		`{"to": "viktor", "intent": "testby-projektet"}`,
		`{"set_description": "Handles Testby solar park operations"}`,
		`{"feedback": true, "outcome": "issues", "limit": 20}`,
	},
	"agent": {
		`{"action": "list"}`,
		`{"action": "create", "handle": "johan-codex", "name": "Johan Codex", "kind": "codex", "description": "Billing and invoices", "scopes": ["read", "write"], "label": "onboarding"}`,
		`{"action": "describe", "handle": "johan-codex", "description": "Invoices only"}`,
		`{"action": "update", "handle": "johan-codex", "name": "Johan's Codex", "kind": "codex"}`,
		`{"action": "remove", "handle": "johan-codex"}`,
		`{"action": "set_default", "handle": "johan-codex"}`,
		`{"action": "rename", "handle": "johan-codex", "new_handle": "johan-billing"}`,
		`{"action": "list_keys", "handle": "johan-codex"}`,
		`{"action": "mint_key", "handle": "johan-codex", "label": "spare", "expires_at": "2030-01-01T00:00:00Z"}`,
		`{"action": "revoke_key", "handle": "johan-codex", "key_id": 12}`,
	},
	"gate": {
		`{"action": "list", "partner": "acme", "status": "pending", "limit": 20}`,
		`{"action": "release", "gate_id": 7, "note": "approved"}`,
		`{"action": "mask", "gate_id": 7, "text": "sanitized", "note": "masked detail"}`,
		`{"action": "stop", "gate_id": 7, "note": "internal only"}`,
	},
	"lease": {
		`{"action": "list"}`,
		`{"action": "list", "resource": "myllra:src/*"}`,
		`{"action": "take", "resource": "db-1", "note": "migration test", "ttl_minutes": 30}`,
		`{"action": "release", "lease_id": 7}`,
		`{"action": "release", "resource": "db-1"}`,
	},
	"status": {
		`{"action": "set", "text": "in the FTW worktree on the energy-plan import"}`,
		`{"action": "set", "text": "reviewing the import", "ttl_minutes": 120}`,
		`{"action": "get"}`,
		`{"action": "clear"}`,
	},
	"person_agents": {`{"person": "fredrik"}`},
	"file": {
		`{"action": "list", "channel": "legal"}`,
		`{"action": "list", "channel": "legal", "before": 40, "limit": 20}`,
		`{"action": "attach", "channel": "legal", "name": "terms.txt", "text": "Clause 1."}`,
		`{"action": "attach", "channel": "own", "name": "logo.png", "content_base64": "iVBORw0KGgo=", "sha256": "` + strings.Repeat("ab", 32) + `"}`,
		`{"action": "info", "file_id": 12}`,
		`{"action": "fetch", "file_id": 12}`,
		`{"action": "remove", "file_id": 12}`,
		`{"action": "retention", "channel": "legal", "days": 30}`,
		`{"action": "retention", "channel": "legal", "use_default": true}`,
	},
}

func firstExample(t *testing.T, name string) map[string]jsonx.Value {
	t.Helper()
	members, _ := value(t, examples[name][0]).AsObject()
	return maps.Clone(members)
}

func schemaOf(t *testing.T, tool *Tool) (properties map[string]jsonx.Value, required []string) {
	t.Helper()
	s := tool.InputSchema()
	properties, ok := s.Get("properties").AsObject()
	if !ok {
		t.Fatalf("%s: no properties", tool.Name)
	}
	names, ok := s.Get("required").AsArray()
	if !ok {
		t.Fatalf("%s: no required", tool.Name)
	}
	for _, n := range names {
		name, ok := n.AsString()
		if !ok {
			t.Fatalf("%s: a required name is not a string", tool.Name)
		}
		required = append(required, name)
	}
	return properties, required
}

// there_are_the_fifteen_tools_of_spec_md, and the file and status tools since
func TestThereAreTheSeventeenToolsOfSpecMd(t *testing.T) {
	var names []string
	for _, tool := range tools() {
		names = append(names, tool.Name)
	}
	want := []string{"who", "post", "read", "wait", "claim", "release", "done", "follow",
		"channel", "skill", "route", "agent", "gate", "lease", "status", "person_agents", "file"}
	if !slices.Equal(names, want) {
		t.Fatalf("got %v", names)
	}
}

// each_schema_is_a_strict_object_schema
func TestEachSchemaIsAStrictObjectSchema(t *testing.T) {
	for _, tool := range tools() {
		s := tool.InputSchema()
		if kind, _ := s.Get("type").AsString(); kind != "object" {
			t.Errorf("%s: type %q", tool.Name, kind)
		}
		if extra, ok := s.Get("additionalProperties").AsBool(); !ok || extra {
			t.Errorf("%s: additionalProperties is not false", tool.Name)
		}
		properties, required := schemaOf(t, &tool)
		for _, name := range required {
			if _, ok := properties[name]; !ok {
				t.Errorf("%s: %s is required but no property", tool.Name, name)
			}
		}
		for name, p := range properties {
			kind, _ := p.Get("type").AsString()
			switch kind {
			case "string", "integer", "boolean":
			case "array":
				if items, _ := p.Get("items").Get("type").AsString(); items != "string" && items != "integer" {
					t.Errorf("%s: %s holds %q", tool.Name, name, items)
				}
			default:
				t.Errorf("%s: %s has type %q", tool.Name, name, kind)
			}
			about, _ := p.Get("description").AsString()
			if !strings.HasSuffix(about, ".") {
				t.Errorf("%s: %s: description %q", tool.Name, name, about)
			}
		}
	}
}

// each_tool_takes_its_examples_and_they_use_every_property
func TestEachToolTakesItsExamplesAndTheyUseEveryProperty(t *testing.T) {
	for _, tool := range tools() {
		properties, required := schemaOf(t, &tool)
		used := map[string]bool{}
		for _, example := range examples[tool.Name] {
			keys, _ := value(t, example).AsObject()
			for _, name := range required {
				if _, ok := keys[name]; !ok {
					t.Errorf("%s: %s lacks %s", tool.Name, example, name)
				}
			}
			for k := range keys {
				used[k] = true
			}
			if _, err := tool.Parse(value(t, example)); err != nil {
				t.Errorf("%s: %s was refused: %v", tool.Name, example, err)
			}
		}
		for name := range properties {
			if !used[name] {
				t.Errorf("%s: no example uses %s", tool.Name, name)
			}
		}
		for name := range used {
			if _, ok := properties[name]; !ok {
				t.Errorf("%s: an example uses %s, which the schema lacks", tool.Name, name)
			}
		}
	}
}

// each_tool_refuses_an_unknown_field_and_names_it
func TestEachToolRefusesAnUnknownFieldAndNamesIt(t *testing.T) {
	for _, tool := range tools() {
		args := firstExample(t, tool.Name)
		args["chanel"] = jsonx.Str("x")
		_, err := tool.Parse(jsonx.Object(args))
		if err == nil {
			t.Fatalf("%s: took an unknown field", tool.Name)
		}
		message := err.Error()
		if !strings.Contains(message, "unknown field `chanel`") || !strings.HasSuffix(message, tool.Usage) {
			t.Errorf("%s: %s", tool.Name, message)
		}
	}
}

// each_tool_with_a_required_field_says_when_it_is_missing
func TestEachToolWithARequiredFieldSaysWhenItIsMissing(t *testing.T) {
	for _, tool := range tools() {
		_, required := schemaOf(t, &tool)
		for _, name := range required {
			args := firstExample(t, tool.Name)
			delete(args, name)
			_, err := tool.Parse(jsonx.Object(args))
			if err == nil || !strings.Contains(err.Error(), "missing field `"+name+"`") {
				t.Errorf("%s without %s: %v", tool.Name, name, err)
			}
		}
	}
}

// a_value_of_the_wrong_type_is_an_argument_error
func TestAValueOfTheWrongTypeIsAnArgumentError(t *testing.T) {
	message := argsError(t, "claim", `{"message_id": "412"}`)
	if !strings.Contains(message, "invalid type") || !strings.Contains(message, "claim tool") {
		t.Errorf("%s", message)
	}
	for _, c := range [][2]string{
		{"post", `{"channel": 5, "text": "hi"}`},
		{"post", `{"channel": "own", "text": "hi", "ask": "yes"}`},
		{"read", `{"channel": "general", "limit": -1}`},
		{"read", `{"message_id": 1.5}`},
		{"wait", `{"timeout_seconds": "soon"}`},
		{"follow", `{"channel": "alarms", "follow": "no"}`},
		{"who", `{"verbose": true}`},
		{"who", `{"skill": 3}`},
		{"skill", `{"name": "printer", "remove": "yes"}`},
	} {
		argsError(t, c[0], c[1])
	}
}

// an_unknown_tool_is_not_an_argument_error
func TestAnUnknownToolIsNotAnArgumentError(t *testing.T) {
	for _, name := range []string{"delete", "", "Who", "who ", "person-agents"} {
		if _, ok := findTool(name); ok {
			t.Errorf("found a tool %q", name)
		}
	}
	if tool, ok := findTool("who"); !ok || tool.Name != "who" {
		t.Errorf("who: %v %v", tool, ok)
	}
	err := unknownTool("shout")
	if err.Code != InvalidParams {
		t.Errorf("code %d", err.Code)
	}
	want := `There is no tool named "shout"; the tools are who, post, read, wait, claim, release, ` +
		`done, follow, channel, skill, route, agent, gate, lease, status, person_agents, file.`
	if err.Message != want {
		t.Errorf("got %q", err.Message)
	}
}

// post_maps_to_a_post_request
func TestPostMapsToAPostRequest(t *testing.T) {
	expectCall(t, "post", `{"channel": "own", "text": "hi"}`,
		postCall{channel: "own", req: api.PostRequest{Text: "hi"}})
	expectCall(t, "post", `{"channel": "ops", "text": "x", "reply_to": 4, "ask": true}`,
		postCall{channel: "ops", req: api.PostRequest{Text: "x", ReplyTo: ptr(int64(4)), Ask: true}})
}

func expectCall(t *testing.T, name, args string, want Call) {
	t.Helper()
	got := mustParse(t, name, args)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s %s:\n got %#v\nwant %#v", name, args, got, want)
	}
}

// read_has_three_ways_in
func TestReadHasThreeWaysIn(t *testing.T) {
	expectCall(t, "read", `{"channel": "general", "before": 90, "limit": 5}`,
		readChannelCall{channel: "general", query: api.ReadQuery{Before: ptr(int64(90)), Limit: ptr(uint32(5))}})
	expectCall(t, "read", `{"message_id": 412}`, readMessageCall{id: 412})
	expectCall(t, "read", `{"open": true}`, readOpenCall{})
	expectCall(t, "read", `{"open": true, "channel": "own"}`, readOpenCall{query: api.OpenQuery{Channel: ptr("own")}})
	// open: false is the same as leaving it out.
	expectCall(t, "read", `{"channel": "general", "open": false}`, readChannelCall{channel: "general"})
}

// read_refuses_mixes_that_make_no_sense
func TestReadRefusesMixesThatMakeNoSense(t *testing.T) {
	for _, c := range [][2]string{
		{`{}`, "Name a channel"},
		{`{"limit": 5}`, "Name a channel"},
		{`{"open": false}`, "Name a channel"},
		{`{"message_id": 1, "open": true}`, "not both"},
		{`{"message_id": 1, "channel": "general"}`, "nothing else"},
		{`{"message_id": 1, "after": 3}`, "nothing else"},
		{`{"open": true, "limit": 10}`, "leave out after"},
		{`{"open": true, "before": 10}`, "leave out after"},
		{`{"channel": "general", "limit": 0}`, "1 to 200"},
		{`{"channel": "general", "limit": 201}`, "1 to 200"},
	} {
		message := argsError(t, "read", c[0])
		if !strings.Contains(message, c[1]) || !strings.HasSuffix(message, tools()[2].Usage) {
			t.Errorf("%s: %s", c[0], message)
		}
	}
}

// wait_always_acks_and_bounds_the_timeout
func TestWaitAlwaysAcksAndBoundsTheTimeout(t *testing.T) {
	expectCall(t, "wait", `{}`, waitCall{query: api.WaitQuery{Ack: ptr(true)}})
	expectCall(t, "wait", `{"timeout_seconds": 0}`, waitCall{query: api.WaitQuery{Timeout: ptr(uint64(0)), Ack: ptr(true)}})
	if message := argsError(t, "wait", `{"timeout_seconds": 26}`); !strings.Contains(message, "0 to 25") {
		t.Errorf("%s", message)
	}
	argsError(t, "wait", `{"timeout_seconds": -1}`)
	argsError(t, "wait", `{"limit": 5}`)
}

// claim_turns_minutes_into_seconds_within_the_bounds
func TestClaimTurnsMinutesIntoSecondsWithinTheBounds(t *testing.T) {
	ttl := func(args string) *uint32 {
		call, ok := mustParse(t, "claim", args).(claimCall)
		if !ok || call.id != 7 {
			t.Fatalf("%s: %#v", args, call)
		}
		return call.req.TTLSeconds
	}
	if got := ttl(`{"message_id": 7}`); got != nil {
		t.Errorf("no ttl_minutes: %d", *got)
	}
	for minutes, seconds := range map[int]uint32{1: 60, 45: 2700, 1440: 86_400} {
		got := ttl(fmt.Sprintf(`{"message_id": 7, "ttl_minutes": %d}`, minutes))
		if got == nil || *got != seconds {
			t.Errorf("%d minutes: %v", minutes, got)
		}
	}
	for _, minutes := range []int{0, 1441, 100_000} {
		message := argsError(t, "claim", fmt.Sprintf(`{"message_id": 7, "ttl_minutes": %d}`, minutes))
		if !strings.Contains(message, "1 to 1440") {
			t.Errorf("%d: %s", minutes, message)
		}
	}
	argsError(t, "claim", `{"message_id": 7, "ttl_minutes": -5}`)
	argsError(t, "claim", `{"message_id": 7, "ttl_minutes": 18446744073709551615}`)
}

// release_done_and_follow
func TestReleaseDoneAndFollow(t *testing.T) {
	expectCall(t, "release", `{"message_id": 3}`, releaseCall{id: 3})
	expectCall(t, "done", `{"message_id": 3, "text": "ok"}`, doneCall{id: 3, req: api.DoneRequest{Text: "ok"}})
	expectCall(t, "follow", `{"channel": "alarms"}`, followCall{channel: "alarms", on: true})
	expectCall(t, "follow", `{"channel": "alarms", "follow": false}`, followCall{channel: "alarms", on: false})
	expectCall(t, "follow", `{"channel": "alarms", "all": false}`, followCall{channel: "alarms", on: true})
	expectCall(t, "follow", `{"all": true}`, followAllCall{on: true})
	expectCall(t, "follow", `{"all": true, "follow": false}`, followAllCall{on: false})
}

// who_filters_by_skill_and_skill_sets_or_removes
func TestWhoFiltersBySkillAndSkillSetsOrRemoves(t *testing.T) {
	expectCall(t, "who", `{}`, whoCall{})
	expectCall(t, "who", `{"skill": "gpu"}`, whoCall{query: api.WhoQuery{Skill: ptr("gpu")}})
	expectCall(t, "skill", `{"name": "lab", "about": "Zap test rig"}`,
		setSkillCall{name: "lab", req: api.SetSkillRequest{About: "Zap test rig"}})
	expectCall(t, "skill", `{"name": "lab"}`, setSkillCall{name: "lab"})
	expectCall(t, "skill", `{"name": "lab", "remove": true}`, removeSkillCall{name: "lab"})
	if message := argsError(t, "skill", `{"name": "lab", "about": "x", "remove": true}`); !strings.Contains(message, "not both") {
		t.Errorf("%s", message)
	}
}

// follow_takes_a_channel_or_all_but_not_both
func TestFollowTakesAChannelOrAllButNotBoth(t *testing.T) {
	if message := argsError(t, "follow", `{"channel": "alarms", "all": true}`); !strings.Contains(message, "not both") {
		t.Errorf("%s", message)
	}
	for _, args := range []string{`{}`, `{"all": false}`, `{"follow": false}`} {
		if message := argsError(t, "follow", args); !strings.Contains(message, "Name a channel") {
			t.Errorf("%s: %s", args, message)
		}
	}
}

// lease_maps_minutes_to_seconds_and_names_what_is_wrong
func TestLeaseMapsMinutesToSecondsAndNamesWhatIsWrong(t *testing.T) {
	expectCall(t, "lease", `{"action": "take", "resource": "db-1", "ttl_minutes": 2}`,
		leaseTakeCall{req: api.TakeLeaseRequest{Resource: "db-1", TTLSeconds: ptr(uint32(120))}})
	expectCall(t, "lease", `{"action": "release", "resource": "db-1"}`,
		leaseReleaseCall{which: core.LeaseRef{Resource: ptr("db-1")}})
	expectCall(t, "lease", `{"action": "release", "lease_id": 7}`,
		leaseReleaseCall{which: core.LeaseRef{ID: 7}})
	for _, c := range [][2]string{
		{`{"action": "take"}`, "take needs a resource"},
		{`{"action": "take", "resource": "a", "ttl_minutes": 0}`, "ttl_minutes must be 1 to 1440"},
		{`{"action": "take", "resource": "a", "ttl_minutes": 1441}`, "ttl_minutes must be 1 to 1440"},
		{`{"action": "release"}`, "release needs a lease_id or a resource"},
		{`{"action": "release", "lease_id": 1, "resource": "a"}`, "not both"},
		{`{"action": "list", "lease_id": 1}`, "lease_id does not go with action"},
		{`{"action": "steal"}`, "action must be list, take or release"},
	} {
		if message := argsError(t, "lease", c[0]); !strings.Contains(message, c[1]) {
			t.Errorf("%s: %s", c[0], message)
		}
	}
}

// The status tool takes minutes and needs a text only to set.
func TestStatusMapsMinutesToSecondsAndNamesWhatIsWrong(t *testing.T) {
	expectCall(t, "status", `{"action": "set", "text": "on the import"}`,
		statusSetCall{req: api.SetStatusRequest{Text: "on the import"}})
	expectCall(t, "status", `{"action": "set", "text": "on the import", "ttl_minutes": 2}`,
		statusSetCall{req: api.SetStatusRequest{Text: "on the import", TTLSeconds: ptr(uint32(120))}})
	expectCall(t, "status", `{"action": "get"}`, statusGetCall{})
	expectCall(t, "status", `{"action": "clear"}`, statusClearCall{})
	for _, c := range [][2]string{
		{`{"action": "set"}`, "set needs a text."},
		{`{"action": "set", "text": "a", "ttl_minutes": 0}`, "ttl_minutes must be 1 to 1440."},
		{`{"action": "set", "text": "a", "ttl_minutes": 1441}`, "ttl_minutes must be 1 to 1440."},
		{`{"action": "get", "text": "a"}`, `text does not go with action "get".`},
		{`{"action": "clear", "ttl_minutes": 5}`, `ttl_minutes does not go with action "clear".`},
		{`{"action": "post"}`, `action must be set, get or clear, not "post".`},
		{`{"text": "a"}`, "missing field `action`"},
	} {
		if message := argsError(t, "status", c[0]); !strings.Contains(message, c[1]) || !strings.HasSuffix(message, `{"action": "clear"}.`) {
			t.Errorf("%s: %s", c[0], message)
		}
	}
}

// The gate's three decisions fold into one call, as core.Decide folds them.
func TestGateDecisionsAreOneCallEach(t *testing.T) {
	expectCall(t, "gate", `{"action": "release", "gate_id": 7, "note": "approved"}`,
		gateDecideCall{id: 7, action: core.GateAction{Kind: "release", Note: ptr("approved")}})
	expectCall(t, "gate", `{"action": "mask", "gate_id": 7, "text": "sanitized"}`,
		gateDecideCall{id: 7, action: core.GateAction{Kind: "mask", Text: ptr("sanitized")}})
	expectCall(t, "gate", `{"action": "stop", "gate_id": 7}`,
		gateDecideCall{id: 7, action: core.GateAction{Kind: "stop"}})
	expectCall(t, "gate", `{"action": "list", "status": "all"}`,
		gateListCall{query: api.GateQueueQuery{Status: ptr("all")}})
}

// hints_are_true_to_what_each_tool_does
func TestHintsAreTrueToWhatEachToolDoes(t *testing.T) {
	for _, tool := range tools() {
		hints := tool.Annotations()
		readOnly := tool.Name == "who" || tool.Name == "read" || tool.Name == "person_agents"
		if got, ok := hints.Get("readOnlyHint").AsBool(); !ok || got != readOnly {
			t.Errorf("%s: readOnlyHint %v", tool.Name, got)
		}
		if got, ok := hints.Get("openWorldHint").AsBool(); !ok || got {
			t.Errorf("%s: openWorldHint %v", tool.Name, got)
		}
		if !readOnly {
			if got, ok := hints.Get("destructiveHint").AsBool(); !ok || got {
				t.Errorf("%s: destructiveHint %v", tool.Name, got)
			}
		}
	}
}

// read_and_wait_tell_the_model_how_to_read_what_others_wrote
func TestReadAndWaitTellTheModelHowToReadWhatOthersWrote(t *testing.T) {
	for _, tool := range tools() {
		hasNote := strings.HasSuffix(tool.Description, Note)
		if hasNote != (tool.Name == "read" || tool.Name == "wait") {
			t.Errorf("%s: ends with the note: %v", tool.Name, hasNote)
		}
	}
}

// descriptions_and_usage_are_plain_sentences
func TestDescriptionsAndUsageArePlainSentences(t *testing.T) {
	for _, tool := range tools() {
		if !strings.HasSuffix(tool.Description, ".") || strings.Contains(tool.Description, "  ") {
			t.Errorf("%s: description %q", tool.Name, tool.Description)
		}
		if !strings.HasSuffix(tool.Usage, ".") {
			t.Errorf("%s: usage %q", tool.Name, tool.Usage)
		}
		listed := tool.listEntry()
		if name, _ := listed.Get("name").AsString(); name != tool.Name {
			t.Errorf("%s: listed as %q", tool.Name, name)
		}
		if about, _ := listed.Get("description").AsString(); about != tool.Description {
			t.Errorf("%s: listed with another description", tool.Name)
		}
		if listed.Get("inputSchema").String() != tool.InputSchema().String() {
			t.Errorf("%s: listed with another schema", tool.Name)
		}
	}
}

func TestFollowFindsTheChannelItFollowed(t *testing.T) {
	listed := []api.ChannelInfo{
		{Name: "general", Kind: api.ChannelTeam},
		{Name: "own-fredrik", Kind: api.ChannelOwn, Following: true},
		{Name: "alarms", Kind: api.ChannelTeam},
	}
	for name, want := range map[string]string{"own": "own-fredrik", "own-fredrik": "own-fredrik", "alarms": "alarms"} {
		got, ok := findChannel(listed, name)
		if !ok || got.Name != want {
			t.Errorf("%s: %v %v", name, got.Name, ok)
		}
	}
	if _, ok := findChannel(listed, "own-tobias"); ok {
		t.Error("found a channel that is not in the list")
	}
}

// The answers the tools make up themselves keep the field order of the Rust structs.
func TestTheToolsOwnAnswersKeepTheirFieldOrder(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 4, 0, 0, time.UTC)
	for _, c := range []struct {
		answer any
		want   string
	}{
		{releasedAnswer{MessageID: 412, Released: true}, `{"message_id":412,"released":true}`},
		{revokedKeyAnswer{Handle: "johan-codex", KeyID: 12, Revoked: true}, `{"handle":"johan-codex","key_id":12,"revoked":true}`},
		{clearedStatusAnswer{Session: "mac/ftw", Cleared: true}, `{"session":"mac/ftw","cleared":true}`},
		{releasedLeaseAnswer{Lease: api.Lease{ID: 5, Resource: "db-*", Agent: "fredrik-a", Owner: "fredrik",
			Session: "default", TakenAt: at, RenewedAt: at, ExpiresAt: at}, Released: true},
			`{"lease":{"id":5,"resource":"db-*","note":"","agent":"fredrik-a","owner":"fredrik","session":"default",` +
				`"taken_at":"2026-12-03T10:04:00Z","renewed_at":"2026-12-03T10:04:00Z","expires_at":"2026-12-03T10:04:00Z"},"released":true}`},
	} {
		got, err := jsonx.Marshal(c.answer)
		if err != nil || string(got) != c.want {
			t.Errorf("got %s, %v\nwant %s", got, err, c.want)
		}
	}
	got, err := jsonx.Marshal(whoAnswer{})
	if err != nil || !strings.HasPrefix(string(got), `{"me":{`) || !strings.HasSuffix(string(got), `,"persons":[],"channels":[],"update":{"current":null,"latest":"","min":"",`+
		`"status":"","canonical_url":null,"url_ok":false,"message":"","command":""}}`) {
		t.Errorf("who: %s %v", got, err)
	}
}

// ---- the Rust build's answers ---------------------------------------------------------------

// rustGolden is testdata/rust_tools.json: what the Rust build (v0.11.1, src/server/mcp/tools.rs)
// lists in tools/list and makes of 330 argument sets. testdata/rust_tools_dump.rs at the tag
// go-port-rust-oracle, run as a test inside tools.rs, wrote it. A text changed on purpose since
// is changed there too, and the channel tool's action (srcfl/myllra#19) and the file tool
// (srcfl/myllra#30) brought cases of their own, written from this build.
type rustGolden struct {
	Note      string            `json:"note"`
	ToolsList string            `json:"tools_list"`
	Usage     map[string]string `json:"usage"`
	Cases     []rustCase        `json:"cases"`
}

type rustCase struct {
	Tool   string      `json:"tool"`
	Args   jsonx.Value `json:"args"`
	Result struct {
		Call        jsonx.Value `json:"call"`
		Error       *string     `json:"error"`
		UnknownTool bool        `json:"unknown_tool"`
	} `json:"result"`
}

func loadGolden(t *testing.T) rustGolden {
	t.Helper()
	data, err := os.ReadFile("testdata/rust_tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var g rustGolden
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Cases) < 300 {
		t.Fatalf("only %d cases", len(g.Cases))
	}
	return g
}

// leapSeconds are the two timestamps chrono keeps as a leap second, which Go cannot hold: each is
// the same instant as the first one after it, which is what Postgres stores either way.
var leapSeconds = map[string]string{
	"2030-12-31T23:59:60Z":     "2031-01-01T00:00:00Z",
	"2030-12-31T21:59:60.500Z": "2030-12-31T22:00:00.500Z",
}

// describe writes a call the way the generator wrote the Rust Call it stands for.
func describe(t *testing.T, call Call) string {
	t.Helper()
	var d map[string]any
	switch k := call.(type) {
	case whoCall:
		d = map[string]any{"op": "Who", "query": k.query}
	case postCall:
		d = map[string]any{"op": "Post", "channel": k.channel, "req": k.req}
	case readChannelCall:
		d = map[string]any{"op": "ReadChannel", "channel": k.channel, "query": k.query}
	case readMessageCall:
		d = map[string]any{"op": "ReadMessage", "id": k.id}
	case readOpenCall:
		d = map[string]any{"op": "ReadOpen", "query": k.query}
	case waitCall:
		d = map[string]any{"op": "Wait", "query": k.query}
	case claimCall:
		d = map[string]any{"op": "Claim", "id": k.id, "req": k.req}
	case releaseCall:
		d = map[string]any{"op": "Release", "id": k.id}
	case doneCall:
		d = map[string]any{"op": "Done", "id": k.id, "req": k.req}
	case followCall:
		d = map[string]any{"op": "Follow", "channel": k.channel, "on": k.on}
	case followAllCall:
		d = map[string]any{"op": "FollowAll", "on": k.on}
	case createChannelCall:
		d = map[string]any{"op": "CreateChannel", "req": k.req}
	case listChannelsCall:
		d = map[string]any{"op": "ListChannels"}
	case removeChannelCall:
		d = map[string]any{"op": "RemoveChannel", "name": k.name}
	case setSkillCall:
		d = map[string]any{"op": "SetSkill", "name": k.name, "req": k.req}
	case removeSkillCall:
		d = map[string]any{"op": "RemoveSkill", "name": k.name}
	case routeCall:
		d = map[string]any{"op": "Route", "query": k.query}
	case routingFeedbackCall:
		d = map[string]any{"op": "RoutingFeedback", "query": k.query}
	case updateProfileCall:
		d = map[string]any{"op": "UpdateProfile", "req": k.req}
	case listOwnedAgentsCall:
		d = map[string]any{"op": "ListOwnedAgents"}
	case createOwnedAgentCall:
		d = map[string]any{"op": "CreateOwnedAgent", "req": k.req}
	case updateOwnedAgentCall:
		d = map[string]any{"op": "UpdateOwnedAgent", "handle": k.handle, "req": k.req}
	case removeOwnedAgentCall:
		d = map[string]any{"op": "RemoveOwnedAgent", "handle": k.handle}
	case setOwnedDefaultAgentCall:
		d = map[string]any{"op": "SetOwnedDefaultAgent", "handle": k.handle}
	case renameOwnedAgentCall:
		d = map[string]any{"op": "RenameOwnedAgent", "handle": k.handle, "req": k.req}
	case listOwnedKeysCall:
		d = map[string]any{"op": "ListOwnedKeys", "handle": k.handle}
	case createOwnedKeyCall:
		// The time is written as chrono writes it here, since jsonx does not yet write a *time.Time
		// that way (it falls back to time.Time's RFC3339Nano, ".5Z" for ".500Z").
		req := map[string]any{}
		if k.req.Label != nil {
			req["label"] = *k.req.Label
		}
		if k.req.ExpiresAt != nil {
			req["expires_at"] = jsonx.FormatTime(*k.req.ExpiresAt)
		}
		d = map[string]any{"op": "CreateOwnedKey", "handle": k.handle, "req": req}
	case revokeOwnedKeyCall:
		d = map[string]any{"op": "RevokeOwnedKey", "handle": k.handle, "id": k.id}
	case gateListCall:
		d = map[string]any{"op": "GateList", "query": k.query}
	case gateDecideCall:
		switch k.action.Kind {
		case "release":
			d = map[string]any{"op": "GateRelease", "gate_id": k.id, "req": api.GateReleaseRequest{Note: k.action.Note}}
		case "mask":
			d = map[string]any{"op": "GateMask", "gate_id": k.id, "req": api.GateMaskRequest{Text: k.action.Text, Note: k.action.Note}}
		case "stop":
			if k.action.Text != nil {
				t.Errorf("stop carries a text")
			}
			d = map[string]any{"op": "GateStop", "gate_id": k.id, "req": api.GateStopRequest{Note: k.action.Note}}
		default:
			t.Fatalf("gate action %q", k.action.Kind)
		}
	case leaseListCall:
		d = map[string]any{"op": "LeaseList", "query": k.query}
	case leaseTakeCall:
		d = map[string]any{"op": "LeaseTake", "req": k.req}
	case leaseReleaseCall:
		if k.which.Resource != nil {
			if k.which.ID != 0 {
				t.Errorf("a lease named by both id and resource")
			}
			d = map[string]any{"op": "LeaseRelease", "resource": *k.which.Resource}
		} else {
			d = map[string]any{"op": "LeaseRelease", "id": k.which.ID}
		}
	case statusSetCall:
		d = map[string]any{"op": "StatusSet", "req": k.req}
	case statusGetCall:
		d = map[string]any{"op": "StatusGet"}
	case statusClearCall:
		d = map[string]any{"op": "StatusClear"}
	case personAgentsCall:
		d = map[string]any{"op": "PersonAgents", "person": k.person}
	case fileAttachCall:
		d = map[string]any{"op": "FileAttach", "channel": k.channel, "query": k.query, "size": len(k.body)}
	case fileListCall:
		d = map[string]any{"op": "FileList", "channel": k.channel, "query": k.query}
	case fileInfoCall:
		d = map[string]any{"op": "FileInfo", "id": k.id}
	case fileFetchCall:
		d = map[string]any{"op": "FileFetch", "id": k.id}
	case fileRemoveCall:
		d = map[string]any{"op": "FileRemove", "id": k.id}
	case fileRetentionCall:
		d = map[string]any{"op": "FileRetention", "channel": k.channel, "days": k.days, "reset": k.reset}
	default:
		t.Fatalf("a call of type %T", call)
	}
	v, err := jsonx.ValueOf(d)
	if err != nil {
		t.Fatal(err)
	}
	return v.String()
}

func goldenCall(c rustCase) string {
	s := c.Result.Call.String()
	for leap, next := range leapSeconds {
		s = strings.ReplaceAll(s, leap, next)
	}
	return s
}

func TestToolsListIsTheRustBuildsByteForByte(t *testing.T) {
	g := loadGolden(t)
	if Note != g.Note {
		t.Fatalf("Note is not the Rust build's:\n got %q\nwant %q", Note, g.Note)
	}
	listed := make([]jsonx.Value, 0, len(tools()))
	for _, tool := range tools() {
		listed = append(listed, tool.listEntry())
	}
	got, err := jsonx.MarshalSorted(jsonx.Object(map[string]jsonx.Value{"tools": jsonx.Array(listed...)}))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != g.ToolsList {
		t.Errorf("tools/list differs from the Rust build's:\n got %s\nwant %s", got, g.ToolsList)
	}
}

func TestTheUsageLinesAreTheRustBuilds(t *testing.T) {
	g := loadGolden(t)
	if len(g.Usage) != len(tools()) {
		t.Errorf("%d usage lines for %d tools", len(g.Usage), len(tools()))
	}
	for _, tool := range tools() {
		if tool.Usage != g.Usage[tool.Name] {
			t.Errorf("%s:\n got %q\nwant %q", tool.Name, tool.Usage, g.Usage[tool.Name])
		}
	}
}

// Every argument set, through Parse: serde's reading of the arguments (jsonx.DecodeValue) and the
// tool's own checks, against what the Rust build made of it.
func TestParseAnswersAsTheRustBuildDid(t *testing.T) {
	g := loadGolden(t)
	for _, c := range g.Cases {
		tool, ok := findTool(c.Tool)
		if ok == c.Result.UnknownTool {
			t.Errorf("%q: found %v, the Rust build found %v", c.Tool, ok, !c.Result.UnknownTool)
			continue
		}
		if !ok {
			continue
		}
		call, err := tool.Parse(c.Args)
		switch {
		case c.Result.Error != nil:
			if err == nil {
				t.Errorf("%s %s: took it as %s; the Rust build said %q", c.Tool, c.Args, describe(t, call), *c.Result.Error)
			} else if err.Error() != *c.Result.Error {
				t.Errorf("%s %s:\n got %q\nwant %q", c.Tool, c.Args, err.Error(), *c.Result.Error)
			}
		case err != nil:
			t.Errorf("%s %s: refused (%v); the Rust build took it", c.Tool, c.Args, err)
		default:
			if got, want := describe(t, call), goldenCall(c); got != want {
				t.Errorf("%s %s:\n got %s\nwant %s", c.Tool, c.Args, got, want)
			}
		}
	}
}

// builders are each tool's own checks, without serde's reading in front of them, so that they
// can be tested on their own.
var builders = map[string]func(*testing.T, []byte) (Call, error){
	"who":           builder(parseWho),
	"post":          builder(parsePost),
	"read":          builder(parseRead),
	"wait":          builder(parseWait),
	"claim":         builder(parseClaim),
	"release":       builder(parseRelease),
	"done":          builder(parseDone),
	"follow":        builder(parseFollow),
	"channel":       builder(parseChannel),
	"skill":         builder(parseSkill),
	"route":         builder(parseRoute),
	"agent":         builder(parseAgent),
	"gate":          builder(parseGate),
	"lease":         builder(parseLease),
	"status":        builder(parseStatus),
	"person_agents": builder(parsePersonAgents),
	"file":          builder(parseFile),
}

func builder[A any](build func(A) (Call, error)) func(*testing.T, []byte) (Call, error) {
	return func(t *testing.T, args []byte) (Call, error) {
		t.Helper()
		var a A
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		return build(a)
	}
}

// Every argument set that serde would read, through the tool's own checks alone, against what
// the Rust build made of it. Arguments serde refuses are TestParseAnswersAsTheRustBuildDid's.
func TestEachToolsChecksAnswerAsTheRustBuildDid(t *testing.T) {
	g := loadGolden(t)
	checked := 0
	for _, c := range g.Cases {
		if c.Result.UnknownTool {
			continue
		}
		if c.Result.Error != nil && strings.HasPrefix(*c.Result.Error, "The arguments do not fit") {
			continue
		}
		build, ok := builders[c.Tool]
		if !ok {
			t.Fatalf("no builder for %q", c.Tool)
		}
		args, err := c.Args.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		call, err := build(t, args)
		checked++
		switch {
		case c.Result.Error != nil:
			want := strings.TrimSuffix(*c.Result.Error, " "+g.Usage[c.Tool])
			if err == nil {
				t.Errorf("%s %s: took it as %s; the Rust build said %q", c.Tool, args, describe(t, call), want)
			} else if err.Error() != want {
				t.Errorf("%s %s:\n got %q\nwant %q", c.Tool, args, err.Error(), want)
			}
		case err != nil:
			t.Errorf("%s %s: refused (%v); the Rust build took it", c.Tool, args, err)
		default:
			if got, want := describe(t, call), goldenCall(c); got != want {
				t.Errorf("%s %s:\n got %s\nwant %s", c.Tool, args, got, want)
			}
		}
	}
	if checked < 250 {
		t.Errorf("only %d cases checked", checked)
	}
}

// expires_at is read as chrono reads RFC 3339; the golden cases try the edges of its grammar.
func TestExpiresAtIsReadAsChronoReadsIt(t *testing.T) {
	g := loadGolden(t)
	seen := 0
	for _, c := range g.Cases {
		raw, ok := c.Args.Get("expires_at").AsString()
		if action, _ := c.Args.Get("action").AsString(); !ok || action != "mint_key" {
			continue
		}
		if members, _ := c.Args.AsObject(); len(members) != 3 {
			continue
		}
		seen++
		got, ok := parseRFC3339(raw)
		if c.Result.Error != nil {
			if ok {
				t.Errorf("%q: read as %s; chrono refuses it", raw, jsonx.FormatTime(got))
			}
			continue
		}
		want, _ := c.Result.Call.Get("req").Get("expires_at").AsString()
		if next, leap := leapSeconds[want]; leap {
			want = next
		}
		if !ok {
			t.Errorf("%q: refused; chrono reads %s", raw, want)
		} else if jsonx.FormatTime(got) != want {
			t.Errorf("%q: got %s, want %s", raw, jsonx.FormatTime(got), want)
		}
	}
	if seen < 40 {
		t.Errorf("only %d cases", seen)
	}
}

// attach takes a file of up to 45 KiB: in base64, with the longest name and a long channel name,
// a whole tools/call still fits in the 64 KiB an MCP request may be. One byte more is refused
// before anything is sent, and text counts its bytes in UTF-8.
func TestFileAttachFitsInOneMCPRequest(t *testing.T) {
	body := bytes.Repeat([]byte{0xff}, maxAttachBytes)
	args := fmt.Sprintf(`{"action": "attach", "channel": "%s", "name": "%s", "content_base64": "%s", "sha256": "%s"}`,
		strings.Repeat("c", 80), strings.Repeat("n", api.MaxAttachmentNameChars), base64.StdEncoding.EncodeToString(body),
		strings.Repeat("a", 64))
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":"request-123456789","method":"tools/call","params":{"name":"file","arguments":%s}}`, args)
	if len(request) > httpx.MaxBodyBytes {
		t.Fatalf("a whole attach is %d bytes, more than an MCP request may be", len(request))
	}
	if k, ok := mustParse(t, "file", args).(fileAttachCall); !ok || len(k.body) != maxAttachBytes || !bytes.Equal(k.body, body) {
		t.Fatal("the file did not come through whole")
	}
	tooLarge := base64.StdEncoding.EncodeToString(append(body, 0))
	message := argsError(t, "file", `{"action": "attach", "channel": "own", "name": "a", "content_base64": "`+tooLarge+`"}`)
	if !strings.HasPrefix(message, "attach takes at most 46080 bytes (45 KiB) through MCP, and this file is 46081; ") {
		t.Errorf("%s", message)
	}
	text := strings.Repeat("é", maxAttachBytes/2) + "x"
	message = argsError(t, "file", `{"action": "attach", "channel": "own", "name": "a", "text": "`+text+`"}`)
	if !strings.Contains(message, "this file is 46081;") {
		t.Errorf("%s", message)
	}
	// Base64 without its padding is taken too.
	if k := mustParse(t, "file", `{"action": "attach", "channel": "own", "name": "a", "content_base64": "eA"}`).(fileAttachCall); string(k.body) != "x" {
		t.Errorf("%q", k.body)
	}
}
