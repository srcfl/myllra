package mcp

import (
	"testing"

	"github.com/srcfl/myllra/internal/jsonx"
)

// asValue is what v writes as, read back: how a client sees an answer.
func asValue(t *testing.T, v any) jsonx.Value {
	t.Helper()
	data, err := jsonx.MarshalSorted(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jsonx.Parse(data)
	if err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	return out
}

// jsonOf is v as compact JSON with sorted keys.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := jsonx.MarshalSorted(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// readBody is parseMessage of body, skipped while the JSON reader is a stub.
func readBody(t *testing.T, body string) (message, *envelopeError) {
	t.Helper()
	var m message
	var err *envelopeError
	ported(t, func() { m, err = parseMessage([]byte(body)) })
	return m, err
}

func codeAndID(t *testing.T, body string) (int64, string) {
	t.Helper()
	_, err := readBody(t, body)
	if err == nil {
		t.Fatalf("%s was read", body)
	}
	return err.err.Code, jsonOf(t, err.id)
}

// jsonrpc.rs: reads_a_request
func TestReadsARequest(t *testing.T) {
	got, err := readBody(t, `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)
	if err != nil || got.kind != request || jsonOf(t, got.id) != "7" || got.method != "tools/list" || !got.params.IsNull() {
		t.Errorf("%+v %v", got, err)
	}
	got, err = readBody(t, `{"jsonrpc":"2.0","id":"a","method":"x","params":{"k":1}}`)
	if err != nil || got.kind != request || jsonOf(t, got.id) != `"a"` || got.method != "x" || jsonOf(t, got.params) != `{"k":1}` {
		t.Errorf("%+v %v", got, err)
	}
}

// jsonrpc.rs: null_params_count_as_none_and_an_array_is_kept_for_the_method_to_refuse
func TestNullParamsCountAsNoneAndAnArrayIsKeptForTheMethodToRefuse(t *testing.T) {
	got, err := readBody(t, `{"jsonrpc":"2.0","id":1,"method":"ping","params":null}`)
	if err != nil || got.kind != request || !got.params.IsNull() {
		t.Errorf("%+v %v", got, err)
	}
	got, err = readBody(t, `{"jsonrpc":"2.0","id":1,"method":"ping","params":[1]}`)
	if _, isArray := got.params.AsArray(); err != nil || got.kind != request || !isArray {
		t.Errorf("%+v %v", got, err)
	}
}

// jsonrpc.rs: reads_a_notification_and_a_response
func TestReadsANotificationAndAResponse(t *testing.T) {
	got, err := readBody(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if err != nil || got.kind != notification || got.method != "notifications/initialized" {
		t.Errorf("%+v %v", got, err)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":3,"result":{}}`,
		`{"jsonrpc":"2.0","id":3,"error":{"code":1,"message":"no"}}`,
		// A response needs no id: the client may answer a request it could not read.
		`{"jsonrpc":"2.0","result":{}}`,
	} {
		if got, err := readBody(t, body); err != nil || got.kind != response {
			t.Errorf("%s: %+v %v", body, got, err)
		}
	}
}

// jsonrpc.rs: a_body_that_is_not_json_is_a_parse_error_with_a_null_id
func TestABodyThatIsNotJSONIsAParseErrorWithANullID(t *testing.T) {
	for _, body := range []string{"", "{", "not json", `{"jsonrpc":"2.0",}`, "\xff\xfe"} {
		if code, id := codeAndID(t, body); code != ParseErrorCode || id != "null" {
			t.Errorf("%q: %d %s", body, code, id)
		}
	}
}

// jsonrpc.rs: a_batch_is_refused
func TestABatchIsRefused(t *testing.T) {
	_, err := readBody(t, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if err == nil || err.err.Code != InvalidRequest || !err.id.IsNull() ||
		err.err.Message != "Batches are not supported; send one JSON-RPC message per request." {
		t.Errorf("%+v", err)
	}
	if code, id := codeAndID(t, "[]"); code != InvalidRequest || id != "null" {
		t.Errorf("[]: %d %s", code, id)
	}
}

// jsonrpc.rs: json_that_is_not_a_request_is_invalid
func TestJSONThatIsNotARequestIsInvalid(t *testing.T) {
	for _, body := range []string{
		"5",
		`"ping"`,
		"null",
		`{"id":1,"method":"ping"}`,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1}`,
		`{"jsonrpc":"2.0","id":1,"method":5}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":"x"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
	} {
		if code, _ := codeAndID(t, body); code != InvalidRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
}

// jsonrpc.rs: an_invalid_request_echoes_a_good_id_only
func TestAnInvalidRequestEchoesAGoodIDOnly(t *testing.T) {
	if code, id := codeAndID(t, `{"jsonrpc":"1.0","id":9,"method":"ping"}`); code != InvalidRequest || id != "9" {
		t.Errorf("%d %s", code, id)
	}
	if code, id := codeAndID(t, `{"jsonrpc":"2.0","id":[9],"method":"ping"}`); code != InvalidRequest || id != "null" {
		t.Errorf("%d %s", code, id)
	}
	if code, id := codeAndID(t, `{"jsonrpc":"2.0","id":"s","method":5}`); code != InvalidRequest || id != `"s"` {
		t.Errorf("%d %s", code, id)
	}
}

// jsonrpc.rs: answers_have_the_json_rpc_shape
func TestAnswersHaveTheJSONRPCShape(t *testing.T) {
	if got := jsonOf(t, resultAnswer(jsonx.Int(1), struct{}{})); got != `{"id":1,"jsonrpc":"2.0","result":{}}` {
		t.Error(got)
	}
	got := jsonOf(t, failureAnswer(jsonx.Str("x"), &RPCError{Code: MethodNotFound, Message: "No."}))
	if got != `{"error":{"code":-32601,"message":"No."},"id":"x","jsonrpc":"2.0"}` {
		t.Error(got)
	}
	// An envelope error that could read no id answers with a null one.
	got = jsonOf(t, (&envelopeError{err: RPCError{Code: InvalidRequest, Message: "No."}}).answer())
	if got != `{"error":{"code":-32600,"message":"No."},"id":null,"jsonrpc":"2.0"}` {
		t.Error(got)
	}
}
