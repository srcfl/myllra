// Package core is what the server does, apart from how a request arrives: every operation of
// src/server/ops as a method on *Service, plus the caller, admin and actor types, the audit
// writer and the client-session record. REST (httpapi), MCP (mcp) and the portal call the same
// methods; none of them runs SQL of its own.
//
// Conventions:
//
//   - A method takes ctx first, then the *Caller (or the Admin proof), then typed arguments from
//     package api, and returns a typed answer from api and an error.
//   - A failure the caller should see is an *apierr.Error with the Rust build's exact text. Any
//     other error (a database call, a context) is returned wrapped and is classified and logged
//     once by the transport (apierr.Classify). Never log in an operation what the transport logs.
//   - SQL is text, identical to the Rust build's, next to the operation that runs it; what
//     several domains share (the message select, the delivery scan, the live-agent predicate)
//     lives in sql.go. Lock keys come from db's registry.
//   - Never log a key, token, hook address or message text. Types that hold one hide it in
//     String and LogValue.
//
// One file per domain, named after the Rust module (messages.go for ops/messages.rs). The
// package stays one package because the operations call each other (messages and partners,
// claims and partners, people and claims and webhooks); the plain logic they share already lives
// below it (rules, mentions, secrets, gate, limits).
package core
