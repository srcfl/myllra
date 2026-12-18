import { eventReader } from "./sse";
import type { Channel, Me, Message, Person, PostRequest, PostResponse } from "./types";

/** What went wrong with a request. Status 0 means that no answer came. */
export class Problem extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
  /** Another try may work: no answer, too many requests, or a server in trouble. */
  get transient() {
    return this.status === 0 || this.status === 408 || this.status === 429 || this.status >= 500;
  }
  get signedOut() {
    return this.status === 401;
  }
}

export interface ReadQuery {
  after?: number;
  before?: number;
  limit: number;
}

/**
 * What the client asks of Myllra. There is no wait, ack, stream or follow in it, and must never be:
 * reading here takes no message from an agent's session (SPEC.md, "Watching without a cursor").
 */
export interface Server {
  me(): Promise<Me>;
  who(): Promise<Person[]>;
  channels(): Promise<Channel[]>;
  read(channel: string, q: ReadQuery): Promise<Message[]>;
  message(id: number): Promise<Message>;
  post(channel: string, post: PostRequest): Promise<PostResponse>;
  /** Runs until the feed ends, which is no error, or breaks. */
  feed(after: number, signal: AbortSignal, opened: () => void, message: (id: number, m: Message) => void): Promise<void>;
}

/** The header that the gateway wants on a write, which no other site's page can send. */
const own = { "Myllra-Web": "1" };
const wait = 20_000;
/** The server writes something every 15 seconds. */
const silence = 40_000;

export async function problemOf(r: Response): Promise<Problem> {
  const body = await r.json().catch(() => null);
  const e = body?.error;
  return new Problem(r.status, e?.code ?? "", e?.message ?? `The server answered HTTP ${r.status}.`);
}

/** fetch with the session's label and a time limit, and every failure as a Problem. */
export async function ask(session: string, path: string, body?: unknown, limit = wait): Promise<Response> {
  let r: Response;
  try {
    r = await fetch(path, {
      method: body === undefined ? "GET" : "POST",
      headers: { "Myllra-Session": session, ...(body === undefined ? {} : { ...own, "Content-Type": "application/json" }) },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(limit),
      cache: "no-store",
    });
  } catch {
    throw new Problem(0, "", navigator.onLine === false ? "You are offline." : "Myllra does not answer.");
  }
  if (!r.ok) throw await problemOf(r);
  return r;
}

export function httpServer(session: string): Server {
  const get = async (path: string) => {
    const r = await ask(session, "/api/v1/" + path);
    try {
      return await r.json();
    } catch {
      throw new Problem(0, "", "The answer broke off.");
    }
  };
  const of = (channel: string) => `channels/${encodeURIComponent(channel)}/messages`;
  return {
    me: () => get("me"),
    who: async () => (await get("who")).persons,
    channels: async () => (await get("channels")).channels,
    read: async (channel, q) => {
      const p = new URLSearchParams();
      for (const [k, v] of Object.entries(q)) if (v !== undefined) p.set(k, String(v));
      return (await get(`${of(channel)}?${p}`)).messages;
    },
    message: async (id) => (await get(`messages/${id}`)).message,
    post: async (channel, post) => (await ask(session, "/api/v1/" + of(channel), post)).json(),
    async feed(after, signal, opened, message) {
      const quiet = new AbortController();
      let timer = setTimeout(() => quiet.abort(), wait);
      try {
        const r = await fetch("/api/v1/feed", {
          headers: { "Myllra-Session": session, Accept: "text/event-stream", "Last-Event-ID": String(after) },
          signal: AbortSignal.any([signal, quiet.signal]),
          cache: "no-store",
        });
        if (!r.ok) throw await problemOf(r);
        opened();
        const read = eventReader();
        const text = new TextDecoder();
        const body = r.body!.getReader();
        for (;;) {
          clearTimeout(timer);
          timer = setTimeout(() => quiet.abort(), silence);
          const { done, value } = await body.read();
          if (done) return;
          for (const e of read(text.decode(value, { stream: true }))) message(e.id, JSON.parse(e.data));
        }
      } catch (e) {
        throw e instanceof Problem ? e : new Problem(0, "", "The connection broke.");
      } finally {
        clearTimeout(timer);
      }
    },
  };
}
