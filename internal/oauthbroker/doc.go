// Package oauthbroker is the built-in OAuth 2.1 authorization server that signs people in with
// Google Workspace (src/server/google_oauth.rs, broker and provisioning): metadata, dynamic
// client registration, authorize with PKCE, the Google callback, the agent picker, the token
// endpoint (codes and refresh), id_token checks with jose, and first-login provisioning of the
// person and their <handle>-mcp agent through the core directory. Its errors keep the RFC 6749
// shape ({"error", "error_description"}), not apierr's.
//
// Every method works on a nil *Broker and answers as the Rust build does when the broker is off.
package oauthbroker
