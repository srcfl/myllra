// Package httpx reads requests and writes responses the way the Rust build's extractors and
// IntoResponse impls did (src/server/http/extract.rs): bodies of at most 64 KiB, JSON and query
// errors as 400 invalid with serde's text inside, JSON written with jsonx, and every failure as
// {"error": {"code", "message"}} with Retry-After when it has one. REST, MCP, the OAuth broker and
// the portal all use it, so a failure looks the same wherever it comes from.
package httpx
