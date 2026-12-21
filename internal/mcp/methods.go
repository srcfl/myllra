package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/version"
)

// The JSON-RPC methods (src/server/mcp/methods.rs). Each is one entry in methodTable, so the
// answer to a method this server does not have lists exactly the ones it has. Bad params to one
// of them is -32602; bad arguments to a tool are not, see tools.go.

// exchange is one request's caller and the service that answers it.
type exchange struct {
	events *Events
	svc    *core.Service
	caller *core.Caller
}

// A method answers one request. params is null when the request had none, else an object or an
// array. The answer is written with its keys sorted, as serde_json wrote the json! value.
type method struct {
	name   string
	answer func(ctx context.Context, x exchange, params jsonx.Value) (any, *RPCError)
}

// methodInitialize is where the client says what it is and the version is chosen.
const methodInitialize = "initialize"

// methodTable is every method, in the order the answer to an unknown one names them. Only
// tools/call and resources/read touch the database.
var methodTable = []method{
	{methodInitialize, initializeWithEvents},
	{"ping", func(context.Context, exchange, jsonx.Value) (any, *RPCError) {
		return struct{}{}, nil
	}},
	{"tools/list", func(_ context.Context, _ exchange, params jsonx.Value) (any, *RPCError) {
		return listTools(params)
	}},
	{"tools/call", callTool},
	{"resources/list", func(context.Context, exchange, jsonx.Value) (any, *RPCError) {
		return listResources(), nil
	}},
	{"resources/templates/list", func(context.Context, exchange, jsonx.Value) (any, *RPCError) {
		return listResourceTemplates(), nil
	}},
	{"resources/read", readResource},
	{"resources/subscribe", subscribe("resources/subscribe")},
	{"resources/unsubscribe", subscribe("resources/unsubscribe")},
	{"prompts/list", func(context.Context, exchange, jsonx.Value) (any, *RPCError) {
		return listPrompts(), nil
	}},
	{"prompts/get", func(_ context.Context, _ exchange, params jsonx.Value) (any, *RPCError) {
		return getPrompt(params)
	}},
}

// answer answers one request.
func answer(ctx context.Context, x exchange, name string, params jsonx.Value) (any, *RPCError) {
	if x.events != nil {
		switch name {
		case "events/list":
			return eventList(ctx, x, params)
		case "events/subscribe":
			return eventSubscribe(ctx, x, params)
		case "events/unsubscribe":
			return eventUnsubscribe(ctx, x, params)
		}
	}
	for _, m := range methodTable {
		if m.name == name {
			return m.answer(ctx, x, params)
		}
	}
	names := make([]string, len(methodTable))
	for i, m := range methodTable {
		names[i] = m.name
	}
	return nil, &RPCError{Code: MethodNotFound, Message: fmt.Sprintf(
		"This server has no method \"%s\"; it answers %s.", name, inWords(names))}
}

// inWords lists names as a sentence does: "a, b and c".
func inWords(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// ---- initialize -----------------------------------------------------------------------------

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type initializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    serverCapabilities `json:"capabilities"`
	ServerInfo      serverInfo         `json:"serverInfo"`
	Instructions    string             `json:"instructions"`
}

type serverCapabilities struct {
	Events    *struct{}            `json:"events,omitempty"`
	Tools     listChanged          `json:"tools"`
	Resources resourceCapabilities `json:"resources"`
	Prompts   listChanged          `json:"prompts"`
}

type listChanged struct {
	ListChanged bool `json:"listChanged"`
}

type resourceCapabilities struct {
	Subscribe   bool `json:"subscribe"`
	ListChanged bool `json:"listChanged"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// initialize answers with the version, what the server can do, and the instructions. The
// client's own clientInfo is recorded by the endpoint, before this runs.
func initialize(params jsonx.Value) (any, *RPCError) {
	const hint = `initialize needs params with a protocolVersion string, such as {"protocolVersion": "2025-11-25"}`
	var p initializeParams
	if err := readParams(params, &p, hint+" (params must be an object).", func(serde string) string {
		return hint + " (" + serde + ")."
	}); err != nil {
		return nil, err
	}
	return initializeResult{
		ProtocolVersion: negotiate(p.ProtocolVersion),
		Capabilities: serverCapabilities{
			Resources: resourceCapabilities{Subscribe: true},
		},
		ServerInfo:   serverInfo{Name: ServerName, Version: version.Version},
		Instructions: Instructions,
	}, nil
}

// ---- tools ----------------------------------------------------------------------------------

// Tool is one tool as tools/list shows it, with its parser. The table is in tools.go.
type Tool struct {
	Name        string
	Title       string
	Description string
	// Usage says what to send, in one line; argument errors end with it.
	Usage       string
	InputSchema func() jsonx.Value
	Annotations func() jsonx.Value
	// Parse reads the arguments into a call. A failure is an argument error, written as a
	// tool result with isError so the model can fix it, ending with Usage.
	Parse func(args jsonx.Value) (Call, error)
}

// Call is one parsed tool call. Run returns the whole tool result (success or failure).
type Call interface {
	Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value
}

// listTools lists every tool in one page, so a cursor is never needed and is ignored.
func listTools(params jsonx.Value) (any, *RPCError) {
	if _, isObject := params.AsObject(); !params.IsNull() && !isObject {
		return nil, invalidParams("tools/list takes an object as params.")
	}
	all := tools()
	listed := make([]jsonx.Value, len(all))
	for i := range all {
		listed[i] = all[i].listEntry()
	}
	return struct {
		Tools []jsonx.Value `json:"tools"`
	}{listed}, nil
}

type callParams struct {
	Name      string       `json:"name"`
	Arguments *jsonx.Value `json:"arguments"`
}

// readCall is what tools/call asks for, checked: a known tool and arguments that are an object.
// Arguments that do not fit the tool are no JSON-RPC error: the call they make runs to a tool
// result with isError, so the model sees what is wrong and can fix it.
func readCall(params jsonx.Value) (Call, *RPCError) {
	const hint = `tools/call needs params such as {"name": "who", "arguments": {}}`
	var p callParams
	if err := readParams(params, &p, hint+" (params must be an object).", func(serde string) string {
		return hint + " (" + serde + ")."
	}); err != nil {
		return nil, err
	}
	args := jsonx.Object(nil)
	if p.Arguments != nil && !p.Arguments.IsNull() {
		if _, isObject := p.Arguments.AsObject(); !isObject {
			return nil, invalidParams("The arguments of tools/call must be a JSON object.")
		}
		args = *p.Arguments
	}
	tool, found := findTool(p.Name)
	if !found {
		unknown := unknownTool(p.Name)
		return nil, &unknown
	}
	call, err := tool.Parse(args)
	if err != nil {
		return refusedArguments{message: err.Error()}, nil
	}
	return call, nil
}

// refusedArguments is the call made of arguments the tool cannot use. It runs to their tool
// error and touches nothing.
type refusedArguments struct{ message string }

func (r refusedArguments) Run(context.Context, *core.Service, *core.Caller) jsonx.Value {
	return argumentFailure(r.message)
}

func callTool(ctx context.Context, x exchange, params jsonx.Value) (any, *RPCError) {
	call, err := readCall(params)
	if err != nil {
		return nil, err
	}
	result := call.Run(ctx, x.svc, x.caller)
	return withUpdateNotice(x, call, result), nil
}

// withUpdateNotice adds, once per session and release, a notice to a tool result when the
// caller's myllra is behind or unsupported or it reaches the server at another address, so that
// a model that never calls who still reads it. who carries the update in its answer, so it only
// counts as told.
func withUpdateNotice(x exchange, call Call, result jsonx.Value) jsonx.Value {
	if x.svc == nil || x.caller == nil {
		return result
	}
	update := x.svc.ClientUpdate(x.caller)
	if !x.svc.Clients.NoticeOnce(x.caller.AgentID, x.caller.Session, update) {
		return result
	}
	if _, isWho := call.(whoCall); isWho {
		return result
	}
	return withNotice(result, "Myllra notice: "+update.Message)
}

// ---- params ---------------------------------------------------------------------------------

// readParams reads params into dst as serde_json::from_value reads a struct, once they are an
// object; missing params count as {}. Only an object will do, though serde would also fill a
// struct from an array, by position. notObject is the text for params that are no object, and
// misfit words serde's text for an object that does not fit.
func readParams(params jsonx.Value, dst any, notObject string, misfit func(serde string) string) *RPCError {
	if params.IsNull() {
		params = jsonx.Object(nil)
	}
	if _, isObject := params.AsObject(); !isObject {
		return invalidParams(notObject)
	}
	if err := jsonx.DecodeValue(params, dst, jsonx.DecodeOptions{}); err != nil {
		return invalidParams(misfit(err.Error()))
	}
	return nil
}
