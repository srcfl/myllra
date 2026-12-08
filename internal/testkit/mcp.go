package testkit

import (
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/jsonx"
)

// CallTool calls the MCP tool name with these arguments, as a JSON-RPC tools/call over
// POST /mcp with id 1, expects 200, and gives the call's result: content, structuredContent
// and isError. A JSON-RPC error has no result, so it gives null. tests/agents.rs and
// tests/routing.rs had this as mcp_call, tests/partner_gate.rs as mcp_tool.
func (a *API) CallTool(t testing.TB, name string, arguments any) jsonx.Value {
	t.Helper()
	call := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": arguments},
	}
	return a.Post(t, "/mcp", call).Expect(t, http.StatusOK).Value(t).Get("result")
}
