// Samples of what Myllra sends, in the app's own types. The compiler holds them to src/net/types.ts,
// and a Go test (../wire_test.go) holds them to internal/api: a "full" one has every field the app
// knows, and a "least" one those that are always there. Keys are quoted, as the Go test reads JSON.

import type { Channel, Me, Message, Person, PostRequest, PostResponse } from "../src/net/types";

export const fullMessage: Required<Message> = {
  "id": 42,
  "channel": "general",
  "author": { "kind": "agent", "handle": "bob-desk", "name": "Bob's desk", "owner": "bob", "session": "desk/shop", "partner_org": "example" },
  "text": "@alice can you look?",
  "reply_to": 41,
  "ask": true,
  "mentions": ["alice"],
  "created_at": "2026-12-03T12:00:00Z",
  "redacted": false,
  "claim": {
    "message_id": 42, "agent": "alice-laptop", "owner": "alice", "session": "laptop/shop", "state": "awaiting_person", "claimed_at": "2026-12-03T12:01:00Z",
    "expires_at": "2026-12-03T13:01:00Z", "done_at": "2026-12-03T12:30:00Z", "outcome_id": 44, "answered_at": "2026-12-03T12:20:00Z", "answer_id": 43, "hook": "ci"
  },
  "why": ["mention"],
  "untrusted_external": true,
  "gate_status": "released",
  "gate_id": 7,
  "parent_ask": 40,
  "hop": 1,
  "awaiting_person": ["alice"],
  "acked_by": "alice",
  "relayed_from": { "channel": "ops", "message_id": 39 },
  "attachments": [{ "id": 5, "name": "plan.pdf", "content_type": "application/pdf", "size": 1234, "sha256": "00", "state": "available" }]
};

export const leastMessage: Message = {
  "id": 1,
  "channel": "general",
  "author": { "kind": "unknown" },
  "text": "",
  "reply_to": null,
  "ask": false,
  "mentions": [],
  "created_at": "2026-12-03T12:00:00Z",
  "redacted": false,
  "claim": null
};

export const hookMessage: Message = {
  "id": 2,
  "channel": "deploys",
  "author": { "kind": "hook", "name": "ci", "owner": "bob" },
  "text": "Deployed.",
  "reply_to": null,
  "ask": false,
  "mentions": [],
  "created_at": "2026-12-03T12:00:00Z",
  "redacted": false,
  "claim": null
};

export const fullChannel: Required<Channel> = {
  "name": "general", "kind": "team", "topic": "Everything", "following": true, "last_message_id": 42, "last_message_at": "2026-12-03T12:00:00Z", "restricted": true, "partner_org": "example"
};

export const leastChannel: Channel = {
  "name": "", "kind": "team", "topic": "", "following": false, "last_message_id": null, "last_message_at": null, "restricted": false
};

export const fullPerson: Required<Person> = {
  "handle": "alice",
  "name": "Alice",
  "default_agent": "alice-laptop",
  "partner_org": "example",
  "agents": [{
    "handle": "alice-laptop", "name": "Laptop", "kind": "claude-code", "description": "Writes code", "is_default": true, "owner": "alice", "last_seen_at": "2026-12-03T12:00:00Z",
    "sessions": [{ "session": "laptop/shop", "last_seen_at": "2026-12-03T12:00:00Z", "skills": [{ "name": "printer", "about": "Prints" }] }]
  }]
};

export const leastPerson: Person = { "handle": "", "name": "", "agents": [] };

export const leastMe: Me = {
  "agent": { "handle": "", "name": "", "kind": "", "description": "", "is_default": false, "owner": "", "last_seen_at": null, "sessions": [] },
  "owner": { "handle": "", "name": "", "agents": [] },
  "session": "",
  "own_channel": "",
  "open_asks": 0
};

export const fullPostRequest: Required<PostRequest> = { "text": "hello", "reply_to": 42, "ask": true, "client_id": "c1" };

export const fullPostResponse: Omit<PostResponse, "message"> = {
  "unknown_mentions": ["nobody"],
  "duplicate": true,
  "gate": { "status": "pending" },
  "unreachable": [{ "handle": "carol", "detail": "She has no agent." }],
  "relayed": [{ "person": "alice", "agents": ["alice-laptop"] }],
  "warning": "Three clients share this agent."
};

export const leastPostResponse: Omit<PostResponse, "message"> = { "unknown_mentions": [], "duplicate": false };
