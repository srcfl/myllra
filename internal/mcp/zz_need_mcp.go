package mcp

import "github.com/srcfl/myllra/internal/jsonx"

// What the mcp unit needs from the mcp-tools unit beyond its stub; tools.go on goport/mcp-tools
// has both, with these signatures.

// listEntry is the tool as tools/list shows it (Tool::to_json).
func (t *Tool) listEntry() jsonx.Value { panic("not ported: needed by mcp") }

// unknownTool is the answer to a tools/call that names no tool: a JSON-RPC error -32602.
func unknownTool(name string) RPCError { panic("not ported: needed by mcp") }
