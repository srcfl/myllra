// Package mcp is POST /mcp (and GET for SSE): MCP over Streamable HTTP, stateless, with plain
// JSON answers (src/server/mcp). SPEC.md, "MCP", gives the rules.
//
// The parts: jsonrpc.go reads one JSON-RPC message and writes answers; version.go the protocol
// versions; methods.go initialize, ping, tools/list and tools/call; resources.go resources and
// prompts; results.go turns an answer or an error into a tool result; tools.go is the tool table,
// where each tool is one value: name, title, description, schema, annotations and parser
// together (unit mcp-tools); http.go the route itself: Origin, session, token, 406, status codes.
//
// Every JSON-RPC envelope, initialize answer, tools/list entry, schema and structuredContent
// went through serde_json::Value in the Rust build and so has its keys sorted: write them with
// jsonx.MarshalSorted or as jsonx.Value. Only content[0].text keeps the struct order
// (jsonx.Marshal of the answer).
package mcp
