// Package portal is /portal: a person's own page, signed in with Google through oauthbroker
// (src/server/google_oauth.rs, the portal half and its HTML). Agents, keys, descriptions, the
// default agent, asks to ack, the notify address. Forms carry a CSRF token; pages are rendered
// from templates/ with htmlx and keep their bytes and CSP.
package portal
