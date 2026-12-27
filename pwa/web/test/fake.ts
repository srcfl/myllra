// A small Myllra for the tests of the client: Alice, with alice-claude and alice-codex, is at the
// app; Bob has an agent. It answers as the real server does for what the client asks.

import { Problem, type ReadQuery, type Server } from "../src/net/api";
import type { Agent, Channel, Me, Message, Person, PostRequest, PostResponse } from "../src/net/types";

export const session = "phone-1a2b/web";
export const noon = Date.parse("2026-12-03T12:00:00Z");

const agent = (handle: string, owner: string): Agent => ({
  handle, name: handle, kind: "claude-code", description: "", is_default: handle.endsWith("claude"), owner, last_seen_at: new Date(noon).toISOString(), sessions: [],
});
export const alice: Person = { handle: "alice", name: "Alice", default_agent: "alice-claude", agents: [agent("alice-claude", "alice"), agent("alice-codex", "alice")] };
export const bob: Person = { handle: "bob", name: "Bob", default_agent: "bob-claude", agents: [agent("bob-claude", "bob")] };

export const by = (handle: string, at = "laptop/shop") => ({ kind: "agent" as const, handle, name: handle, owner: handle.split("-")[0]!, session: at });

export class Fake implements Server {
  messages: Message[] = [];
  names = ["general", "own-alice", "ops"];
  following = ["general", "own-alice"];
  requests: string[] = [];
  posts: PostRequest[] = [];
  agent = "alice-claude";
  /** What the next requests fail with. */
  down: Problem | null = null;
  noFeed = false;
  /** The open feeds tell of nothing. */
  quiet = false;
  /** May stand in the way of the n-th post. */
  onPost: ((n: number, stored: () => PostResponse) => Promise<PostResponse> | PostResponse) | null = null;
  feeds = 0;
  private byClient = new Map<string, Message>();
  private open = new Set<{ send: (m: Message) => void; end: (e?: Problem) => void }>();
  private id = 0;

  say(channel: string, text: string, o: Partial<Message> & { silent?: boolean } = {}): Message {
    const { silent, ...rest } = o;
    const m: Message = {
      id: ++this.id, channel, author: by("bob-claude"), text, reply_to: null, ask: false, created_at: new Date(noon + this.id * 1000).toISOString(), redacted: false, claim: null,
      mentions: [...text.matchAll(/@([a-z-]+)/g)].map((m) => m[1]!), ...rest,
    };
    this.messages.push(m);
    if (!silent && !this.quiet) for (const f of [...this.open]) f.send(m);
    return m;
  }
  many(channel: string, n: number, text = "old") {
    for (let i = 0; i < n; i++) this.say(channel, `${text} ${i}`);
  }
  change(id: number, to: Partial<Message>) {
    this.messages = this.messages.map((m) => (m.id === id ? { ...m, ...to } : m));
  }
  /** Ends the open feeds, as the server does now and then. */
  cut(e?: Problem) {
    for (const f of [...this.open]) f.end(e);
  }
  count(request: string) {
    return this.requests.filter((r) => r === request).length;
  }

  private async asked(what: string) {
    this.requests.push(what);
    await Promise.resolve();
    if (this.down) throw this.down;
  }
  async me(): Promise<Me> {
    await this.asked("me");
    return { agent: agent(this.agent, "alice"), owner: alice, session, own_channel: "own-alice", open_asks: 0 };
  }
  async who() {
    await this.asked("who");
    return [alice, bob];
  }
  async channels(): Promise<Channel[]> {
    await this.asked("channels");
    return this.names.map((name) => {
      const last = this.messages.filter((m) => m.channel === name).at(-1);
      return { name, kind: name.startsWith("own-") ? "own" : "team", topic: "", following: this.following.includes(name), last_message_id: last?.id ?? null, last_message_at: last?.created_at ?? null, restricted: false };
    });
  }
  async read(channel: string, q: ReadQuery) {
    await this.asked(`read ${channel}`);
    if (!this.names.includes(channel)) throw new Problem(404, "not_found", "There is no such channel.");
    const all = this.messages.filter((m) => m.channel === channel && m.id > (q.after ?? 0) && m.id < (q.before ?? Infinity));
    return q.after !== undefined ? all.slice(0, q.limit) : all.slice(-q.limit);
  }
  async message(id: number) {
    await this.asked(`message ${id}`);
    const m = this.messages.find((m) => m.id === id);
    if (!m) throw new Problem(404, "not_found", "There is no such message.");
    return m;
  }
  async post(channel: string, post: PostRequest) {
    await this.asked(`post ${channel}`);
    this.posts.push(post);
    const stored = (): PostResponse => {
      const old = this.byClient.get(post.client_id);
      const m = old ?? this.say(channel, post.text, { author: by(this.agent, session), ask: post.ask, reply_to: post.reply_to ?? null });
      this.byClient.set(post.client_id, m);
      return { message: m, unknown_mentions: [], duplicate: !!old };
    };
    return this.onPost ? this.onPost(this.posts.length, stored) : stored();
  }
  async feed(after: number, signal: AbortSignal, opened: () => void, message: (id: number, m: Message) => void) {
    await this.asked(`feed ${after}`);
    if (this.noFeed) throw new Problem(404, "not_found", "There is no such address.");
    this.feeds++;
    opened();
    for (const m of this.messages) if (m.id > after && this.names.includes(m.channel)) message(m.id, m);
    await new Promise<void>((ok, bad) => {
      const f = {
        send: (m: Message) => this.names.includes(m.channel) && message(m.id, m),
        end: (e?: Problem) => {
          this.open.delete(f);
          e ? bad(e) : ok();
        },
      };
      this.open.add(f);
      signal.addEventListener("abort", () => f.end(new Problem(0, "", "aborted")));
    });
  }
}
