// The client without a screen: it keeps the store up to date and sends what the person writes. A port
// of tui/chat (client.go, feed.go, outbox.go) to one thread, where a lock is not needed, and to a
// phone, which stops the app without a word and wakes it hours later.

import { signal } from "@preact/signals-core";
import { Problem, type Server } from "../net/api";
import { maxTextBytes, type Message, type PostResponse } from "../net/types";
import type { Db, Saved } from "./db";
import { everything, same, Store, type Target } from "./store";
import { naming, parse, type Words } from "./words";

const pageSize = 50;
const newSize = 200;
/** More new messages than this in one channel, and it is shown from its newest page. */
const catchUp = 600;
const readsAtOnce = 6;

export interface Timing {
  /** Between two looks at the channel list, while the feed is down and while it is up. */
  list: number;
  listLive: number;
  reconnect: number;
  lastPause: number;
  who: number;
  refresh: number;
  feedAgain: number;
  /** How long a feed must have been open for its end to be nothing unusual. */
  lasted: number;
  sendPause: number;
  save: number;
  /** A cached channel with nothing new is read again after this long: a text may be redacted. */
  recheck: number;
}

export const timing: Timing = {
  list: 2000, listLive: 30_000, reconnect: 1000, lastPause: 30_000, who: 60_000, refresh: 30_000,
  feedAgain: 300_000, lasted: 5000, sendPause: 1000, save: 2000, recheck: 6 * 3600_000,
};

/** How long a message may have waited and still go out by itself. */
const sendWithin = 24 * 3600_000;
const sendTries = 4;

/** A message the person wrote that the server has not confirmed. It goes out again under the same id,
 * so it is stored once however often it is sent. */
export interface Pending {
  clientId: string;
  to: Target;
  typed: string;
  /** Empty until the message it answers has been found. */
  channel: string;
  text: string;
  replyTo?: number;
  ask: boolean;
  at: number;
  /** Why it was not sent; empty while it is on its way. */
  problem: string;
}

export type Link = "starting" | "live" | "connecting" | "polling" | "offline" | "signed-out";

export interface Notice {
  text: string;
  bad: boolean;
}

/** One message between the tabs of a browser, which share one feed. */
export type Shared = { kind: "event"; id: number; message: Message } | { kind: "seen"; ids: number[] } | { kind: "up"; up: boolean };

export interface Options {
  db?: Db | null;
  timing?: Partial<Timing>;
  now?: () => number;
  /** Tells the other tabs. */
  share?: (s: Shared) => void;
}

export class Client {
  readonly store = new Store();
  outbox: Pending[] = [];
  link: Link = "starting";
  problem = "";
  focus: Target = everything;
  /** Goes up when something to show has changed, at most once for each frame. */
  readonly tick = signal(0);
  readonly notice = signal<Notice | null>(null);

  private readonly time: Timing;
  private readonly now: () => number;
  private readonly db: Db | null;
  private readonly share: (s: Shared) => void;
  /** The server has said in this run who is signed in. */
  private known = false;
  private whoAt = -Infinity;
  /** The last message the feed gave: where it goes on. Nothing else may move it, since a page or the
   * answer to a post can run ahead of the feed. */
  private after = 0;
  private started = false;
  private stopped = false;
  private feeding: AbortController | null = null;
  private leads = false;
  private round: Promise<void> | null = null;
  private timers = new Map<string, ReturnType<typeof setTimeout>>();
  private sending = false;
  private posting: { p: Pending; after: number; confirmed: number } | null = null;
  private painting = false;

  constructor(
    private readonly srv: Server,
    o: Options = {},
  ) {
    this.time = { ...timing, ...o.timing };
    this.now = o.now ?? Date.now;
    this.db = o.db ?? null;
    this.share = o.share ?? (() => {});
  }

  // ---- what the screen hears ----

  private changed(save = true) {
    if (save) this.later("save", this.time.save, () => this.save());
    if (this.painting) return;
    this.painting = true;
    const paint = () => {
      this.painting = false;
      this.tick.value++;
    };
    // A page that is hidden gets no frames, but its title and badge still count.
    if (typeof requestAnimationFrame === "undefined" || document.hidden) setTimeout(paint, 0);
    else requestAnimationFrame(paint);
  }

  private setLink(link: Link, problem = "") {
    if (this.stopped || (this.link === link && this.problem === problem)) return;
    this.link = link;
    this.problem = problem;
    this.changed(false);
  }

  private note(text: string, bad: boolean) {
    this.notice.value = { text, bad };
  }

  /** Runs f after a while; a later call for the same name takes its place, but for "save". */
  private later(name: string, ms: number, f: () => void) {
    if (this.stopped || (name === "save" && this.timers.has(name))) return;
    clearTimeout(this.timers.get(name));
    this.timers.set(name, setTimeout(() => {
      this.timers.delete(name);
      f();
    }, ms));
  }

  // ---- start and stop ----

  /** Shows what the last run left, before anything is asked of the network. */
  restore(saved: Saved | null) {
    if (!saved?.state) return;
    const s = this.store;
    const { me, persons, channels, spans, top, unseen } = saved.state;
    s.me = me;
    s.persons = persons;
    s.channels = channels;
    s.startId = top;
    for (const c of channels) {
      const sp = spans[c.name];
      s.spans.set(c.name, { oldest: 0, newest: 0, whole: false, checked: 0, ...sp, loaded: !!sp && (sp.newest > 0 || sp.whole), fresh: false, live: false, older: "" });
    }
    s.add(saved.messages.sort((a, b) => a.id - b.id));
    s.top = Math.max(s.top, top);
    for (const id of unseen) if (s.byId.has(id)) s.unseen.add(id);
    for (const p of saved.outbox.sort((a, b) => a.at - b.at)) {
      if (!p.problem && this.now() - p.at > sendWithin) p.problem = "It waited for over a day, so it did not go out by itself.";
      this.outbox.push(p);
    }
    this.changed(false);
  }

  /** Connects, and stays connected until stop. */
  start() {
    void this.look();
    void this.sendAll();
  }

  stop() {
    this.stopped = true;
    this.unfollow();
    for (const t of this.timers.values()) clearTimeout(t);
    this.timers.clear();
  }

  /** This tab reads the feed for every tab of the browser, or no longer does. */
  lead(leads: boolean) {
    if (this.leads === leads) return;
    this.leads = leads;
    if (leads) {
      // Another tab may have written the cache since this one read it.
      this.db?.forget();
      if (this.started) void this.follow();
      this.changed();
    } else this.unfollow();
  }

  get isLeading() {
    return this.leads;
  }

  /**
   * The app is in front again. What came meanwhile may never have reached it: the connection may be
   * dead without knowing it, and another tab's word may be lost.
   */
  resume(awayFor: number) {
    if (this.stopped || this.link === "signed-out") return;
    if (awayFor > 30_000 || this.link !== "live") {
      for (const sp of this.store.spans.values()) sp.live = false;
      this.started = false;
      this.unfollow();
    }
    this.whoAt = -Infinity;
    void this.look();
    void this.refresh();
    void this.sendAll();
  }

  // ---- the channel list, and what is new in it ----

  /** Looks for what is new now. A look that is under way is as good. */
  look(): Promise<void> {
    this.round ??= this.keepList().finally(() => {
      this.round = null;
    });
    return this.round;
  }

  private backoff = 0;

  private async keepList() {
    let pause = this.time.listLive;
    try {
      const after = await this.lookOnce();
      this.backoff = 0;
      if (this.stopped) return;
      if (!this.started) {
        // Only the list is a common start: a page read, the cache or a post of ours can be ahead.
        this.started = true;
        this.after = after;
        if (this.leads) void this.follow();
        else this.setLink("live");
        void this.refresh();
      } else if (this.leads && !this.up) {
        pause = this.time.list;
        this.setLink(this.legacy ? "polling" : "connecting");
      }
    } catch (e) {
      if (this.failed(e)) return;
      this.backoff = Math.min(Math.max(this.backoff * 2, this.time.list), this.time.lastPause);
      pause = this.backoff;
      if (!this.up) this.setLink("offline", message(e));
    }
    this.later("list", pause, () => void this.look());
  }

  /** Takes note of a problem that ends everything. */
  private failed(e: unknown): boolean {
    if (this.stopped) return true;
    if (!(e instanceof Problem) || !e.signedOut) return false;
    this.setLink("signed-out");
    this.stop();
    return true;
  }

  private async lookOnce(): Promise<number> {
    const s = this.store;
    const askWho = this.now() - this.whoAt >= this.time.who;
    const [me, persons, channels] = await Promise.all([askWho ? this.srv.me() : null, askWho ? this.srv.who() : null, this.srv.channels()]);
    if (this.stopped) return 0;
    if (me && persons) {
      if (s.me && s.me.agent.handle !== me.agent.handle) {
        // Another agent signed in here, which may not read the same channels.
        await this.db?.clear();
        Object.assign(s, new Store());
        this.outbox = [];
      }
      s.me = me;
      s.persons = persons;
      this.whoAt = this.now();
      if (!this.known) {
        this.known = true;
        void this.sendAll();
      }
    }
    s.setChannels(channels);
    let after = 0;
    const reads: string[] = [];
    for (const c of channels) {
      const sp = s.spans.get(c.name)!;
      const last = c.last_message_id ?? 0;
      after = Math.max(after, last);
      if (last > sp.newest || !sp.loaded) reads.push(c.name);
      // Nothing is newer than what is here, so the feed goes on from it. One that was read long ago is
      // read again, as a text in it may be gone.
      else if (!sp.fresh && this.now() - sp.checked > this.time.recheck) reads.push(c.name);
      else sp.fresh = sp.live = true;
    }
    const i = reads.indexOf(this.focus.kind === "channel" ? this.focus.name : s.me?.own_channel ?? "");
    if (i > 0) reads.unshift(...reads.splice(i, 1));
    this.changed();
    await this.readEach(reads);
    return after;
  }

  private async readEach(names: string[]) {
    const queue = [...names];
    let problem: unknown = null;
    await Promise.all(Array.from({ length: Math.min(readsAtOnce, queue.length) }, async () => {
      for (let name; (name = queue.shift()) && !problem; ) {
        try {
          await this.readNew(name);
        } catch (e) {
          // A channel the agent was just shut out of is gone from the next list.
          if (!(e instanceof Problem) || (e.status !== 403 && e.status !== 404)) problem = e;
        }
      }
    }));
    if (problem) throw problem;
  }

  /** Goes on from the newest message that is here, so that no gap stays behind unseen. */
  private async readNew(channel: string) {
    const s = this.store;
    for (let n = 0; n < catchUp; n += newSize) {
      const sp = s.spans.get(channel);
      if (!sp) return;
      if (!sp.fresh) break;
      const page = await this.srv.read(channel, { after: sp.newest, limit: newSize });
      if (this.stopped) return;
      this.confirm(page);
      s.takeNewer(channel, page);
      this.changed();
      if (page.length < newSize) {
        sp.live = true;
        return;
      }
    }
    const page = await this.srv.read(channel, { limit: pageSize });
    if (this.stopped) return;
    this.confirm(page);
    s.takeNewest(channel, page, pageSize, this.now());
    this.changed();
  }

  // ---- the feed ----

  private up = false;
  private legacy = false;

  /** Which run of follow is the current one: an older one ends when it next looks. */
  private run = 0;

  /** Ends the feed, and the pause before the next try. */
  private unfollow() {
    this.run++;
    this.feeding?.abort();
    this.hurry();
    this.up = false;
  }

  private async follow() {
    this.unfollow();
    const run = this.run;
    let pause = 0;
    while (run === this.run && !this.stopped) {
      const attempt = (this.feeding = new AbortController());
      let opened = 0;
      let error: unknown = null;
      this.legacy = false;
      if (!this.up) this.setLink("connecting");
      // The channels are read meanwhile if the feed takes long to open.
      this.later("list", this.time.list, () => void this.look());
      try {
        await this.srv.feed(this.after, attempt.signal, () => {
          if (run !== this.run) return;
          opened = this.now();
          this.setUp(true);
          this.later("list", this.time.listLive, () => void this.look());
        }, (id, m) => {
          if (run !== this.run || id <= this.after) return;
          this.after = id;
          this.take(m);
          this.share({ kind: "event", id, message: m });
        });
      } catch (e) {
        error = e;
      }
      if (run !== this.run || this.failed(error)) return;
      const lasted = opened > 0 && this.now() - opened >= this.time.lasted;
      if (lasted) pause = 0;
      if (!error && lasted) continue; // the server ends a feed now and then
      this.setUp(false);
      this.legacy = error instanceof Problem && error.status === 404;
      this.setLink(this.legacy ? "polling" : "connecting");
      void this.look();
      pause = this.legacy ? this.time.feedAgain : Math.min(Math.max(this.time.reconnect, 2 * pause), this.time.lastPause);
      await new Promise<void>((done) => {
        this.hurry = done;
        this.later("feed", pause, done);
      });
    }
  }

  /** Ends the pause before the next try. */
  private hurry = () => {};

  /** The network is back: there is no need to wait for the next try. */
  online() {
    this.backoff = 0;
    this.hurry();
    this.resume(0);
  }

  private setUp(up: boolean) {
    if (this.up !== up) this.share({ kind: "up", up });
    this.up = up;
    if (up) this.setLink("live");
  }

  private take(m: Message) {
    this.confirm([m]);
    if (this.store.takeEvent(m)) this.changed();
    // Its channel is new. The list decides whether it may be shown, and reads it.
    else void this.look();
  }

  /** Word from another tab. */
  hear(s: Shared) {
    if (s.kind === "event" && !this.leads) {
      this.after = Math.max(this.after, s.id);
      this.take(s.message);
    } else if (s.kind === "seen") {
      let any = false;
      for (const id of s.ids) any = this.store.unseen.delete(id) || any;
      if (any) this.changed(false);
    } else if (s.kind === "up" && !this.leads && this.started) this.setLink(s.up ? "live" : "connecting");
  }

  // ---- what the person does ----

  /** Says which conversation the person looks at: it is kept up to date. */
  lookAt(t: Target) {
    const other = !same(this.focus, t);
    this.focus = t;
    if (other && this.started) void this.refresh();
  }

  /**
   * Reads the conversation in view again, for what the feed does not tell: a claim, an ack, a
   * redaction. It changes only messages that are here, so it can open no gap.
   */
  async refresh() {
    this.later("refresh", this.time.refresh, () => {
      if (typeof document === "undefined" || !document.hidden) void this.refresh();
    });
    const s = this.store;
    let names: string[] = [];
    if (this.focus.kind === "channel") names = [this.focus.name];
    else {
      // In a merged view, the channels of the newest asks that are not done.
      const holds = s.holds(this.focus);
      for (let i = s.messages.length - 1; i >= 0 && names.length < 3; i--) {
        const m = s.messages[i]!;
        if (m.ask && !m.redacted && m.claim?.state !== "done" && !m.acked_by && holds(m) && !names.includes(m.channel)) names.push(m.channel);
      }
    }
    for (const name of names) {
      if (!s.spans.get(name)?.newest) continue;
      try {
        const page = await this.srv.read(name, { limit: pageSize });
        if (this.stopped) return;
        const sp = s.spans.get(name);
        if (sp) sp.checked = this.now();
        if (s.add(page.filter((m) => s.byId.has(m.id)))) this.changed();
      } catch (e) {
        if (this.failed(e)) return;
      }
    }
  }

  /** The person has had these messages on the screen. */
  seen(ids: number[]) {
    const news = ids.filter((id) => this.store.unseen.delete(id));
    if (!news.length) return;
    this.changed();
    this.share({ kind: "seen", ids: news });
  }

  /** The channel that an older page of t comes from: in a merged view, the one that hides the rest. */
  private deepest(t: Target) {
    return t.kind === "channel" ? t.name : this.store.shallowest().name;
  }

  /** What stands above the oldest message of t. */
  above(t: Target): "loading" | "reading" | "failed" | "more" | "start" {
    const s = this.store;
    if (!s.channels) return "loading";
    if (t.kind === "channel" ? !s.spans.get(t.name)?.loaded : [...s.spans.values()].some((sp) => !sp.loaded)) return "loading";
    const sp = s.spans.get(this.deepest(t));
    return !sp || sp.whole ? "start" : sp.older || "more";
  }

  /** Reads the page before what t shows. */
  async older(t: Target) {
    const name = this.deepest(t);
    const sp = this.store.spans.get(name);
    if (!sp?.loaded || sp.whole || sp.older === "reading") return;
    sp.older = "reading";
    this.changed(false);
    try {
      const page = await this.srv.read(name, { before: sp.oldest, limit: pageSize });
      if (this.stopped) return;
      this.store.takeOlder(name, page, pageSize);
      sp.older = "";
    } catch (e) {
      sp.older = "failed";
      if (this.failed(e)) return;
    }
    this.changed(false);
  }

  /** Loads back to a message, such as the one a notification names. */
  async reach(channel: string, id: number): Promise<boolean> {
    const s = this.store;
    for (let i = 0; i < 12 && !s.byId.has(id); i++) {
      const sp = s.spans.get(channel);
      if (!sp) return false;
      if (!sp.loaded || id > sp.newest) {
        try {
          await this.readNew(channel);
        } catch {
          return false;
        }
        if (id > sp.newest) break;
      } else if (sp.whole || id > sp.oldest) break;
      else {
        await this.older({ kind: "channel", name: channel });
        if (sp.older === "failed") break;
      }
    }
    return s.byId.has(id);
  }

  // ---- writing ----

  /**
   * Sends what the person typed in the conversation to. It shows there at once and goes out in the
   * background. A string says what is wrong with the text, and then nothing is sent.
   *
   * Myllra has no direct messages: one to an agent or a person is a post in the own channel that
   * names them, and the server passes a copy on to another person's own channel (SPEC.md, "Reaching a
   * person").
   */
  send(to: Target, typed: string, o: { replyTo?: number; ask?: boolean } = {}): string {
    const me = this.store.me;
    const w: Words | string = parse(typed);
    if (typeof w === "string") return w;
    if (!me) return "Not connected yet: the server has not said who you are.";
    const p: Pending = { clientId: newId(), to, typed, channel: "", text: w.text, ask: w.ask || !!o.ask, at: this.now(), problem: "" };
    const replyTo = w.replyTo ?? o.replyTo;
    if (replyTo) {
      p.replyTo = replyTo;
      const parent = this.store.byId.get(replyTo);
      if (parent) answer(p, parent);
    } else if (to.kind === "all") return "All traffic is for reading. Pick a channel, an agent or a person, or answer a message.";
    else if (to.kind === "channel") p.channel = to.name;
    else {
      p.channel = me.own_channel;
      p.text = naming(w.text, to.name, to.kind === "person" ? this.store.namesOf(to.name) : []);
    }
    const bytes = new TextEncoder().encode(p.text).length;
    if (bytes > maxTextBytes) return `The message is too long: ${bytes} of ${maxTextBytes} bytes.`;
    this.outbox = [...this.outbox, p];
    void this.db?.keepPending(p);
    this.changed(false);
    void this.sendAll();
    return "";
  }

  /** What is on its way in t, or did not get there. */
  pending(t: Target): Pending[] {
    return this.outbox.filter((p) => p !== this.posting?.p || !this.posting.confirmed).filter((p) => t.kind === "all" || same(p.to, t) || (t.kind === "channel" && p.channel === t.name));
  }

  retry(clientId: string) {
    this.outbox = this.outbox.map((p) => (p.clientId === clientId ? { ...p, problem: "", at: this.now() } : p));
    this.changed(false);
    void this.sendAll();
  }

  /** Forgets a message that is not on its way now, and gives it back for the person to change. */
  takeBack(clientId: string): Pending | undefined {
    const p = this.outbox.find((p) => p.clientId === clientId && (p.problem || p !== this.posting?.p));
    if (p) this.done(p);
    return p;
  }

  private done(p: Pending) {
    this.outbox = this.outbox.filter((x) => x.clientId !== p.clientId);
    void this.db?.dropPending(p.clientId);
    this.changed(false);
  }

  /** Posts what is in the outbox, one after the other, so that messages arrive as they were written. */
  private async sendAll() {
    // Not before the server has said who is signed in: what waits may have been written as another
    // agent, and must not go out in this one's name.
    if (this.sending || !this.known) return;
    this.sending = true;
    try {
      for (let p; !this.stopped && (p = this.outbox.find((p) => !p.problem)); ) {
        this.posting = { p, after: this.store.top, confirmed: 0 };
        let got: PostResponse | null = null;
        let error: unknown = null;
        try {
          got = await this.deliver(p);
        } catch (e) {
          error = e;
        }
        const { confirmed } = this.posting;
        this.posting = null;
        if (this.stopped) return;
        if (got || confirmed) {
          // A post that the partner gate holds is no message yet.
          if (got?.message.id) this.store.add([got.message]);
          this.done(p);
          const said = got && outcome(got);
          if (said) this.note(said.text, said.bad);
        } else if (error instanceof Problem && error.transient && this.now() - p.at < sendWithin) {
          // No connection: it stays in the outbox, and goes out when there is one again.
          this.later("send", this.time.lastPause, () => void this.sendAll());
          return;
        } else {
          const failed = { ...p, problem: message(error) };
          this.outbox = this.outbox.map((x) => (x === p ? failed : x));
          void this.db?.keepPending(failed);
          this.changed(false);
          if (this.failed(error)) return;
        }
      }
    } finally {
      this.sending = false;
    }
  }

  private async deliver(p: Pending): Promise<PostResponse> {
    for (let i = 0; ; i++) {
      try {
        if (!p.channel) answer(p, await this.srv.message(p.replyTo!));
        return await this.srv.post(p.channel, { text: p.text, ask: p.ask, client_id: p.clientId, ...(p.replyTo ? { reply_to: p.replyTo } : {}) });
      } catch (e) {
        if (!(e instanceof Problem) || !e.transient || i + 1 >= sendTries || this.stopped) throw e;
        await new Promise((done) => setTimeout(done, this.time.sendPause * 2 ** i));
        if (this.stopped) throw e;
      }
    }
  }

  /**
   * The feed or a page can overtake the answer to a post, and neither names the client's own id. Only
   * the message on its way is matched, never one like it that waits behind it or is from before.
   */
  private confirm(list: Message[]) {
    const now = this.posting;
    if (!now || now.confirmed) return;
    const { p, after } = now;
    const m = list.find((m) => m.id > after && !this.store.byId.has(m.id) && this.store.wroteHere(m) && m.channel === p.channel && m.ask === p.ask &&
      (m.reply_to ?? undefined) === p.replyTo && m.text.trim() === p.text.trim());
    if (m) now.confirmed = m.id;
  }

  // ---- the cache ----

  /** Writes what changed. Only the tab that leads does, so that the cache has one writer. */
  async save() {
    if (this.leads && this.store.me) await this.db?.save(this.store);
  }
}

/**
 * Makes p a post in the channel of the message it answers. The author of a relayed copy cannot see the
 * own channel it lies in, so an answer there names them and is passed back.
 */
function answer(p: Pending, parent: Message) {
  p.channel = parent.channel;
  if (parent.relayed_from && parent.author.kind === "agent") p.text = naming(p.text, parent.author.handle);
}

const message = (e: unknown) => (e instanceof Error ? e.message : "Something went wrong.");

const newId = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");

/** What became of a post, when there is more to tell than that it is there. */
function outcome(r: PostResponse): Notice | null {
  const at = (names: string[], sep: string) => names.map((n) => "@" + n).join(sep);
  const parts: string[] = [];
  let bad = false;
  if (r.gate && r.gate.status !== "released") parts.push(`The partner gate has it: ${r.gate.status}.`);
  for (const x of r.relayed ?? []) parts.push(`Passed on to ${at(x.agents, " ")}.`);
  for (const u of r.unreachable ?? []) {
    parts.push(`It did not reach @${u.handle}: ${u.detail}`);
    bad = true;
  }
  if (r.unknown_mentions?.length) {
    parts.push(`No one is called ${at(r.unknown_mentions, " or ")}.`);
    bad = true;
  }
  if (r.warning) parts.push(r.warning);
  return parts.length ? { text: parts.join(" "), bad } : null;
}
