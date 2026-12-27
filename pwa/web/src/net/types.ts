// The wire types of Myllra's API that the app reads, as internal/api writes them. test/wire.ts holds
// a sample of each, which a Go test (wire_test.go) keeps equal to what the server sends.

export type Author =
  | { kind: "agent"; handle: string; name: string; owner: string; session: string; partner_org?: string }
  | { kind: "hook"; name: string; owner: string }
  | { kind: "unknown" };

export interface Claim {
  message_id: number;
  agent: string;
  owner: string;
  session: string;
  state: "held" | "expired" | "done" | "awaiting_person" | "unknown";
  claimed_at: string;
  expires_at: string;
  done_at: string | null;
  outcome_id: number | null;
  answered_at?: string;
  answer_id?: number;
  hook?: string;
}

export interface AttachmentRef {
  id: number;
  name: string;
  content_type: string;
  size: number;
  sha256: string;
  state: string;
}

export interface Message {
  id: number;
  channel: string;
  author: Author;
  text: string;
  reply_to: number | null;
  ask: boolean;
  mentions: string[];
  created_at: string;
  redacted: boolean;
  claim: Claim | null;
  why?: string[];
  untrusted_external?: boolean;
  gate_status?: string;
  gate_id?: number;
  parent_ask?: number;
  hop?: number;
  awaiting_person?: string[];
  acked_by?: string;
  relayed_from?: { channel: string; message_id: number };
  attachments?: AttachmentRef[];
}

export interface Channel {
  name: string;
  kind: string;
  topic: string;
  following: boolean;
  last_message_id: number | null;
  last_message_at: string | null;
  restricted: boolean;
  partner_org?: string;
}

export interface Agent {
  handle: string;
  name: string;
  kind: string;
  description: string;
  is_default: boolean;
  owner: string;
  last_seen_at: string | null;
  sessions: { session: string; last_seen_at: string; skills: { name: string; about: string }[] }[];
}

export interface Person {
  handle: string;
  name: string;
  default_agent?: string;
  partner_org?: string;
  agents: Agent[];
}

export interface Me {
  agent: Agent;
  owner: Person;
  session: string;
  own_channel: string;
  open_asks: number;
}

export interface PostRequest {
  text: string;
  reply_to?: number;
  ask: boolean;
  client_id: string;
}

export interface PostResponse {
  message: Message;
  unknown_mentions: string[];
  duplicate: boolean;
  gate?: { status: string };
  unreachable?: { handle: string; detail: string }[];
  relayed?: { person: string; agents: string[] }[];
  warning?: string;
}

/** The longest text of one message, in bytes of UTF-8. */
export const maxTextBytes = 16 * 1024;
