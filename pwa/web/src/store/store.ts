// What the client knows: channels, people and messages, and how much of each channel is loaded. The
// rules are those of tui/chat (store.go and conversations.go), where each is explained and tested.
//
// A message never changes here: one that has (an ask that was claimed) is replaced. The list of
// messages is never changed in place either. So a view may compare what it got by identity.

import type { Channel, Me, Message, Person } from "../net/types";

/** How many messages of one channel stay in memory. */
export const keepInMemory = 3000;

export interface Span {
  /** The ids that page reads have covered, with no gap between them. */
  oldest: number;
  newest: number;
  /** The channel has nothing older than oldest. */
  whole: boolean;
  /** When the server was last asked for the newest page: a cached text may have been redacted since. */
  checked: number;

  /** There is something to show, if only from the last run. */
  loaded: boolean;
  /** It came from the server in this run, or the server said that nothing is newer. */
  fresh: boolean;
  /** The feed continues it, so a message from the feed moves newest. */
  live: boolean;
  /** A read for older messages is under way, or did not work. */
  older: "" | "reading" | "failed";
}

const newSpan = (): Span => ({ oldest: 0, newest: 0, whole: false, checked: 0, loaded: false, fresh: false, live: false, older: "" });

export type Kind = "all" | "channel" | "agent" | "person";

/** A conversation: a channel's real name, or the handle of an agent or a person. */
export interface Target {
  kind: Kind;
  name: string;
}

export const everything: Target = { kind: "all", name: "" };
export const same = (a: Target, b: Target) => a.kind === b.kind && a.name === b.name;

export interface Conversation extends Target {
  label: string;
  about: string;
  own: boolean;
  /** A channel the agent does not follow, or an agent or person not seen lately. */
  quiet: boolean;
  unread: number;
  /** One of the unread messages names the person. */
  named: boolean;
}

const seenLately = 10 * 60_000;

export class Store {
  me: Me | null = null;
  persons: Person[] = [];
  channels: Channel[] | null = null;

  messages: Message[] = [];
  byId = new Map<number, Message>();
  spans = new Map<string, Span>();
  /** Messages newer than startId that no one has had on the screen. */
  unseen = new Set<number>();
  startId = 0;
  /** The person reads further back: nothing is dropped from under their eyes. */
  readingBack = false;
  /** The newest id there is, as far as the client has heard. */
  top = 0;

  /** Takes a new channel list. One that is gone from it may no longer be read, so its messages go. */
  setChannels(channels: Channel[]) {
    const first = !this.channels && !this.top;
    this.channels = channels;
    for (const c of channels) {
      let sp = this.spans.get(c.name);
      if (!sp) this.spans.set(c.name, (sp = newSpan()));
      if (c.last_message_id !== null) this.top = Math.max(this.top, c.last_message_id);
      // A list asked for before the first message can still say empty.
      else if (!sp.newest) this.spans.set(c.name, { ...newSpan(), loaded: true, fresh: true, live: true, whole: true });
    }
    if (first) this.startId = this.top;
    const there = new Set(channels.map((c) => c.name));
    for (const name of this.spans.keys()) {
      if (!there.has(name)) {
        this.spans.delete(name);
        this.drop((m) => m.channel === name);
      }
    }
  }

  private drop(gone: (m: Message) => boolean) {
    const kept = this.messages.filter((m) => !gone(m));
    if (kept.length === this.messages.length) return;
    for (const m of this.messages) {
      if (gone(m)) {
        this.byId.delete(m.id);
        this.unseen.delete(m.id);
      }
    }
    this.messages = kept;
  }

  /** Takes messages in, each once, and tells whether anything is new or different. */
  add(list: Message[]): boolean {
    const fresh: Message[] = [];
    let replaced = false;
    for (const m of list) {
      if (!this.spans.has(m.channel)) continue;
      this.top = Math.max(this.top, m.id);
      const old = this.byId.get(m.id);
      if (old) {
        if (!sameMessage(old, m)) {
          this.byId.set(m.id, m);
          replaced = true;
        }
        continue;
      }
      this.byId.set(m.id, m);
      fresh.push(m);
      if (m.id > this.startId && !this.wroteHere(m)) this.unseen.add(m.id);
    }
    if (replaced) this.messages = this.messages.map((m) => this.byId.get(m.id)!);
    if (fresh.length) {
      const sorted = fresh[0]!.id > (this.messages.at(-1)?.id ?? 0) && fresh.every((m, i) => !i || m.id > fresh[i - 1]!.id);
      this.messages = [...this.messages, ...fresh];
      if (!sorted) this.messages.sort((a, b) => a.id - b.id);
    }
    return replaced || fresh.length > 0;
  }

  /**
   * Takes the newest page of a channel, read with limit. What is loaded below it stays only if no
   * message can be missing between them and the server vouched for it in this run.
   */
  takeNewest(channel: string, page: Message[], limit: number, now: number) {
    const sp = this.spans.get(channel);
    if (!sp) return;
    const first = page[0]?.id ?? 0;
    if (page.length < limit) {
      // All there is. A cached message the server no longer shows goes.
      if (!sp.fresh) this.drop((m) => m.channel === channel && m.id < first);
      sp.oldest = first;
      sp.whole = true;
    } else if (!sp.fresh || first > sp.newest) {
      this.drop((m) => m.channel === channel && m.id < first);
      sp.oldest = first;
      sp.whole = false;
    }
    sp.newest = Math.max(sp.newest, page.at(-1)?.id ?? 0);
    sp.loaded = sp.fresh = sp.live = true;
    sp.checked = now;
    this.add(page);
  }

  /** Takes the next page after the span's newest message. */
  takeNewer(channel: string, page: Message[]) {
    const sp = this.spans.get(channel);
    if (!sp) return;
    sp.newest = Math.max(sp.newest, page.at(-1)?.id ?? 0);
    sp.oldest ||= page[0]?.id ?? 0;
    this.add(page);
    this.trim(channel);
  }

  takeOlder(channel: string, page: Message[], limit: number) {
    const sp = this.spans.get(channel);
    if (!sp) return;
    sp.whole = page.length < limit;
    if (page[0]) sp.oldest = Math.min(sp.oldest, page[0].id);
    this.add(page);
  }

  /** Takes a message from the feed. False means that its channel is not known yet. */
  takeEvent(m: Message): boolean {
    const sp = this.spans.get(m.channel);
    if (!sp) return false;
    // A page read has it already. An event that comes again must not undo a redaction, or put a
    // message back that was trimmed.
    if (m.id <= sp.newest) return true;
    this.add([m]);
    if (sp.live) {
      sp.oldest ||= m.id;
      sp.newest = m.id;
      this.trim(m.channel);
    }
    return true;
  }

  private trim(channel: string) {
    if (this.readingBack || this.messages.length <= keepInMemory) return;
    const mine = this.messages.filter((m) => m.channel === channel);
    if (mine.length <= keepInMemory * 1.1) return;
    const first = mine[mine.length - keepInMemory]!.id;
    this.drop((m) => m.channel === channel && m.id < first);
    const sp = this.spans.get(channel)!;
    if (sp.oldest < first) {
      sp.oldest = first;
      sp.whole = false;
    }
  }

  /** Whether m came from this agent in this session. */
  wroteHere(m: Message): boolean {
    return !!this.me && m.author.kind === "agent" && m.author.handle === this.me.agent.handle && m.author.session === this.me.session;
  }

  /** The channel whose loaded messages reach back the least, and its oldest id. */
  shallowest(): { name: string; floor: number } {
    let name = "";
    let floor = 0;
    for (const [n, sp] of this.spans) {
      if (sp.loaded && !sp.whole && sp.oldest > floor) {
        name = n;
        floor = sp.oldest;
      }
    }
    return { name, floor };
  }

  /** The agent's person as `who` gives them, which is newer than `me`. */
  owner(): Person | null {
    const me = this.me;
    return me && (this.persons.find((p) => p.handle === me.owner.handle) ?? me.owner);
  }

  /** A person's handle and those of their agents. */
  namesOf(person: string): string[] {
    const owner = this.owner();
    const p = owner?.handle === person ? owner : this.persons.find((p) => p.handle === person);
    return [person, ...(p?.agents ?? []).map((a) => a.handle)];
  }

  /** The names that mean the person at this client. */
  myNames(): string[] {
    return this.me ? this.namesOf(this.me.owner.handle) : [];
  }

  // ---- what a conversation holds ----

  /**
   * The test for what belongs in t. An agent's conversation has what it wrote, what names it and what
   * answers it, in any channel. A person's has what their agents and this person's agents wrote to
   * each other; the own channel holds the copies the server passed on.
   */
  holds(t: Target): (m: Message) => boolean {
    if (t.kind === "all") return () => true;
    if (t.kind === "channel") return (m) => m.channel === t.name;
    const owners = new Map<string, string>();
    if (t.kind === "person") {
      if (!this.me) return () => false;
      for (const person of [this.me.owner.handle, t.name]) for (const name of this.namesOf(person)) owners.set(name, person);
    }
    return (m) => this.contacts(m, owners, (kind, name) => kind === t.kind && name === t.name);
  }

  /** Visits the agent and person conversations m is part of, until visit says true. */
  private contacts(m: Message, owners: Map<string, string>, visit: (kind: Kind, name: string) => boolean): boolean {
    const a = m.author;
    if (a.kind === "agent" && visit("agent", a.handle)) return true;
    const me = this.me?.owner.handle;
    const addresses = (name: string, person: string | undefined) => {
      if (visit("agent", name)) return true;
      if (a.kind !== "agent" || !person) return false;
      if (a.owner === me) return visit("person", person);
      return person === me && visit("person", a.owner);
    };
    for (const name of m.mentions) if (addresses(name, owners.get(name))) return true;
    if (m.reply_to !== null) {
      const p = this.byId.get(m.reply_to);
      return p?.author.kind === "agent" && addresses(p.author.handle, p.author.owner);
    }
    return false;
  }

  /**
   * What a conversation shows, oldest first. All traffic starts where every channel is loaded: further
   * back it would leave messages out without a word.
   */
  visible(t: Target): Message[] {
    if (t.kind === "all") {
      const { floor } = this.shallowest();
      return this.messages.filter((m) => m.id >= floor);
    }
    return this.messages.filter(this.holds(t));
  }

  /** All traffic, the own channel, the channels followed, the others, the person's agents, people. */
  conversations(now: number): Conversation[] {
    const row = (kind: Kind, name: string, label: string, about: string, quiet = false, own = false): Conversation => ({
      kind, name, label, about, quiet, own, unread: 0, named: false,
    });
    const list = [row("all", "", "All traffic", "Every channel you can read, merged")];
    const me = this.me;
    const owner = this.owner();
    if (!me || !owner) return list;
    const rank = (c: Channel) => (c.name === me.own_channel ? 0 : c.following ? 1 : 2);
    for (const c of [...(this.channels ?? [])].sort((a, b) => rank(a) - rank(b) || (a.name < b.name ? -1 : 1))) {
      const own = c.name === me.own_channel;
      list.push(row("channel", c.name, own ? "own" : c.name, c.topic, !c.following, own));
    }
    const away = (seen: string | null) => !seen || now - Date.parse(seen) >= seenLately;
    for (const a of owner.agents) list.push(row("agent", a.handle, a.handle, a.kind ? `${a.name} (${a.kind})` : a.name, away(a.last_seen_at)));
    const people = this.persons
      // Nothing passes from an own channel to another organisation, and a person with no agent has no
      // one to hear it.
      .filter((p) => p.handle !== owner.handle && p.agents.length > 0 && p.partner_org === owner.partner_org)
      .sort((a, b) => (a.handle < b.handle ? -1 : 1));
    for (const p of people)
      list.push(row("person", p.handle, p.handle, p.name + (p.default_agent ? `, through @${p.default_agent}` : ""), p.agents.every((a) => away(a.last_seen_at))));
    if (this.unseen.size) this.countUnread(list);
    return list;
  }

  private countUnread(list: Conversation[]) {
    const rows = new Map(list.map((c) => [c.kind + " " + c.name, c]));
    const owners = new Map<string, string>();
    for (const c of list) if (c.kind === "person") for (const name of this.namesOf(c.name)) owners.set(name, c.name);
    const mine = this.myNames();
    for (const name of mine) owners.set(name, mine[0]!);
    for (const id of this.unseen) {
      const m = this.byId.get(id);
      if (!m) continue;
      const named = m.mentions.some((n) => mine.includes(n));
      const counted = new Set<Conversation>();
      const count = (kind: Kind, name: string) => {
        const c = rows.get(kind + " " + name);
        if (c && !counted.has(c)) {
          counted.add(c);
          c.unread++;
          c.named ||= named;
        }
        return false;
      };
      count("all", "");
      count("channel", m.channel);
      this.contacts(m, owners, count);
    }
  }

  /** How many unread messages are for the person: they name them, or ask in their own channel. */
  unreadForMe(): number {
    const mine = new Set(this.myNames());
    let n = 0;
    for (const id of this.unseen) {
      const m = this.byId.get(id);
      if (m && (m.mentions.some((x) => mine.has(x)) || (m.ask && m.channel === this.me?.own_channel))) n++;
    }
    return n;
  }
}

/** Whether what can change of a message has not: its text goes when redacted, and an ask moves on. */
function sameMessage(a: Message, b: Message): boolean {
  const of = (m: Message) => JSON.stringify([m.redacted, m.text, m.claim, m.acked_by, m.awaiting_person ?? [], m.gate_status, m.attachments ?? []]);
  return of(a) === of(b);
}
