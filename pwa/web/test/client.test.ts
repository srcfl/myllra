import "fake-indexeddb/auto";
import { afterEach, expect, test } from "vitest";
import { Problem } from "../src/net/api";
import { Client, type Options, type Timing } from "../src/store/client";
import { Db } from "../src/store/db";
import { everything, type Target } from "../src/store/store";
import type { PostResponse } from "../src/net/types";
import { by, Fake, session } from "./fake";

const general: Target = { kind: "channel", name: "general" };
const own: Target = { kind: "channel", name: "own-alice" };
const quick: Partial<Timing> = { list: 5, listLive: 10_000, reconnect: 5, lastPause: 20, refresh: 10_000, feedAgain: 40, lasted: 0, sendPause: 2, save: 5 };

const open: Client[] = [];
function client(f: Fake, o: Options = {}) {
  const c = new Client(f, { ...o, timing: { ...quick, ...o.timing } });
  open.push(c);
  return c;
}
/** A client of the one tab there is, connected. */
async function run(f: Fake, o: Options = {}) {
  const c = client(f, o);
  c.lead(true);
  c.start();
  await until("live", () => c.link === "live");
  return c;
}
afterEach(() => open.splice(0).forEach((c) => c.stop()));

async function until(what: string, ok: () => unknown) {
  for (const end = Date.now() + 3000; !ok(); await new Promise((r) => setTimeout(r, 1))) if (Date.now() > end) throw new Error("never: " + what);
}
const rest = (ms = 30) => new Promise((r) => setTimeout(r, ms));
const texts = (c: Client, t = general) => c.store.visible(t).map((m) => m.text);
const gone = new Problem(0, "", "Myllra does not answer.");

test("new messages come by the feed, and what comes while it is away is not lost", async () => {
  const f = new Fake();
  f.say("general", "one");
  const c = await run(f);
  expect(texts(c)).toEqual(["one"]);
  f.say("general", "two");
  expect(texts(c)).toEqual(["one", "two"]);
  f.down = gone;
  f.cut(gone);
  f.say("general", "three", { silent: true });
  f.say("ops", "elsewhere", { silent: true });
  await until("offline", () => c.link === "offline");
  f.down = null;
  await until("live again", () => c.link === "live");
  f.say("general", "four");
  expect(texts(c)).toEqual(["one", "two", "three", "four"]);
  expect(texts(c, everything)).toHaveLength(5);
  expect(f.requests.some((r) => r === "feed 2")).toBe(true);
});

test("the server ends a feed now and then, and the next one opens at once", async () => {
  const f = new Fake();
  f.say("general", "one");
  const c = await run(f);
  const lists = f.count("channels");
  for (let i = 0; i < 3; i++) {
    const n = f.feeds;
    f.cut();
    f.say("general", "more " + i, { silent: true });
    await until("the next feed", () => f.feeds > n && texts(c).length === i + 2);
    expect(c.link).toBe("live");
  }
  expect(f.count("channels")).toBe(lists);
});

test("only an event moves where the feed goes on", async () => {
  const f = new Fake();
  f.say("general", "one");
  const c = await run(f);
  // The answer to a post is ahead of the feed, which has yet to tell of the message before it.
  f.onPost = () => {
    f.say("general", "from bob", { silent: true });
    return { message: f.say("general", "mine", { silent: true, author: by("alice-claude", session) }), unknown_mentions: [], duplicate: false };
  };
  c.send(general, "mine");
  await until("sent", () => !c.outbox.length);
  expect(texts(c)).toEqual(["one", "mine"]);
  f.cut();
  await until("the one before it", () => texts(c).length === 3);
  expect(texts(c)).toEqual(["one", "from bob", "mine"]);
});

test("a server without the feed is polled", async () => {
  const f = new Fake();
  f.noFeed = true;
  f.say("general", "one");
  const c = client(f);
  c.lead(true);
  c.start();
  await until("polling", () => c.link === "polling");
  f.say("general", "two");
  await until("the new message", () => texts(c).length === 2);
  f.noFeed = false;
  await until("live", () => c.link === "live");
});

test("a message from a channel that was not known shows after the list allows it", async () => {
  const f = new Fake();
  f.say("general", "one");
  const c = await run(f);
  f.names.push("new");
  f.say("new", "hello");
  expect(texts(c, everything)).toEqual(["one"]);
  await until("the channel", () => texts(c, everything).length === 2);
  expect(c.store.channels!.some((x) => x.name === "new")).toBe(true);
});

test("the app wakes after a long sleep with nothing missing and no gap hidden", async () => {
  const f = new Fake();
  f.many("general", 60);
  const c = await run(f);
  expect(texts(c)).toHaveLength(50);
  // Its connection is dead and does not say so; what comes is told to no one.
  for (let i = 0; i < 70; i++) f.say("general", `asleep ${i}`, { silent: true });
  c.resume(3600_000);
  await until("all of it", () => texts(c).length === 120);
  await until("live", () => c.link === "live");
  expect(c.store.visible(general).every((m, i, all) => !i || m.id === all[i - 1]!.id + 1)).toBe(true);
  expect(f.requests).toContain("feed 130");
  // So much that only the newest page is worth it: the scrollback starts over rather than lie.
  for (let i = 0; i < 1000; i++) f.say("general", `away ${i}`, { silent: true });
  c.resume(3600_000);
  await until("the newest", () => texts(c).at(-1) === "away 999");
  expect(c.store.visible(general).every((m, i, all) => !i || m.id === all[i - 1]!.id + 1)).toBe(true);
  // One loop reads the feed, however often the app sleeps.
  const feeds = f.feeds;
  for (let i = 0; i < 5; i++) c.resume(3600_000);
  await until("live", () => c.link === "live" && f.feeds > feeds);
  await rest();
  f.say("general", "awake");
  expect(texts(c).filter((t) => t === "awake")).toHaveLength(1);
  expect(f.feeds - feeds).toBeLessThanOrEqual(2);
});

test("what the feed does not tell, the conversation in view learns", async () => {
  const f = new Fake();
  const ask = f.say("general", "who?", { ask: true });
  const secret = f.say("general", "the password is x");
  const c = await run(f);
  c.lookAt(general);
  await until("the look", () => f.count("read general") > 1);
  f.change(ask.id, { claim: { message_id: 1, agent: "bob-claude", owner: "bob", session: "x", state: "held", claimed_at: "", expires_at: "", done_at: null, outcome_id: null } });
  f.change(secret.id, { redacted: true, text: "" });
  f.say("general", "not told of yet", { silent: true });
  await c.refresh();
  expect(c.store.byId.get(ask.id)!.claim?.agent).toBe("bob-claude");
  // It only corrects: a newer message waits for the feed, or a gap could hide before it.
  expect(texts(c)).toEqual(["who?", ""]);
});

test("older messages are read page by page, to the start", async () => {
  const f = new Fake();
  f.many("general", 120);
  const c = await run(f);
  expect(c.above(general)).toBe("more");
  await c.older(general);
  expect(texts(c)).toHaveLength(100);
  f.down = gone;
  await c.older(general);
  expect(c.above(general)).toBe("failed");
  f.down = null;
  await c.older(general);
  expect(c.above(general)).toBe("start");
  expect(texts(c)).toHaveLength(120);
});

test("a notification leads to its message, also one far back", async () => {
  const f = new Fake();
  f.many("general", 300);
  const c = await run(f);
  expect(await c.reach("general", 290)).toBe(true);
  expect(await c.reach("general", 120)).toBe(true);
  expect(await c.reach("general", 9999)).toBe(false);
  expect(await c.reach("nowhere", 1)).toBe(false);
});

test("where a message goes", async () => {
  const f = new Fake();
  const q = f.say("ops", "ready?");
  const copy = f.say("own-alice", "@alice-claude lunch?", { relayed_from: { channel: "own-bob", message_id: 1 } });
  const c = await run(f);
  const at = (to: Target, typed: string, o = {}) => {
    expect(c.send(to, typed, o)).toBe("");
    const p = c.outbox.at(-1)!;
    return [p.channel, p.text, p.ask, p.replyTo];
  };
  expect(at(general, "hi")).toEqual(["general", "hi", false, undefined]);
  expect(at(general, "/ask who?")).toEqual(["general", "who?", true, undefined]);
  expect(at(general, "who?", { ask: true })).toEqual(["general", "who?", true, undefined]);
  expect(at({ kind: "agent", name: "alice-codex" }, "test it")).toEqual(["own-alice", "@alice-codex test it", false, undefined]);
  expect(at({ kind: "person", name: "bob" }, "lunch?")).toEqual(["own-alice", "@bob lunch?", false, undefined]);
  expect(at({ kind: "person", name: "bob" }, "@bob-claude lunch?")).toEqual(["own-alice", "@bob-claude lunch?", false, undefined]);
  expect(at(everything, "yes", { replyTo: q.id })).toEqual(["ops", "yes", false, q.id]);
  expect(at(everything, `/reply ${q.id} no`)).toEqual(["ops", "no", false, q.id]);
  expect(at(own, "noon", { replyTo: copy.id })).toEqual(["own-alice", "@bob-claude noon", false, copy.id]);
  expect(c.send(everything, "hi")).toContain("All traffic is for reading");
  expect(c.send(general, "/oops")).toContain("no command");
  expect(c.send(general, "å".repeat(8193))).toContain("too long");
  await until("all sent", () => !c.outbox.length);
  expect(f.posts).toHaveLength(9);
});

test("a message shows at once and once, whichever of its answer and the feed comes first", async () => {
  const f = new Fake();
  const c = await run(f);
  let answer!: () => void;
  f.onPost = (_, stored) => new Promise((ok) => {
    answer = () => ok(stored());
  });
  c.send(general, "hello");
  expect(c.pending(general).map((p) => p.text)).toEqual(["hello"]);
  expect(c.pending(everything)).toHaveLength(1);
  expect(c.pending(own)).toHaveLength(0);
  await until("it is on its way", () => f.posts.length === 1);
  // The same words from before, or from another session, confirm nothing.
  f.say("general", "hello");
  expect(c.pending(general)).toHaveLength(1);
  answer();
  await until("sent", () => !c.outbox.length);
  expect(texts(c)).toEqual(["hello", "hello"]);

  // The feed tells of it, and the answer never comes.
  f.onPost = async (_, stored) => {
    stored();
    expect(c.pending(general)).toHaveLength(0);
    await rest(5);
    throw gone;
  };
  c.send(general, "again");
  await until("sent", () => !c.outbox.length);
  expect(texts(c).filter((t) => t === "again")).toHaveLength(1);
});

test("what is written without a connection waits, and goes out once, in order", async () => {
  const f = new Fake();
  const c = await run(f);
  f.quiet = true;
  f.onPost = (n, stored) => {
    if (n === 1) stored(); // it arrived, but no one hears so
    throw gone;
  };
  c.send(general, "first");
  c.send(general, "second");
  await until("several tries", () => f.posts.length > 4);
  expect(c.outbox.map((p) => p.problem)).toEqual(["", ""]);
  f.onPost = null;
  c.online();
  await until("sent", () => !c.outbox.length);
  expect(f.messages.map((m) => m.text)).toEqual(["first", "second"]);
  expect(new Set(f.posts.filter((p) => p.text === "first").map((p) => p.client_id)).size).toBe(1);
});

test("a message that is refused says why, holds up no other, and can be changed or sent again", async () => {
  const f = new Fake();
  const c = await run(f);
  f.onPost = (n, stored) => {
    if (n === 1) throw new Problem(403, "forbidden", "You may not post here.");
    return stored();
  };
  c.send(general, "no");
  c.send(general, "yes");
  await until("the second", () => texts(c).includes("yes"));
  const [p] = c.outbox;
  expect(p).toMatchObject({ typed: "no", problem: "You may not post here." });
  c.retry(p!.clientId);
  await until("the first", () => texts(c).includes("no"));
  f.onPost = () => { throw new Problem(400, "invalid", "No."); };
  c.send(general, "never");
  await until("refused", () => c.outbox[0]?.problem);
  expect(c.takeBack(c.outbox[0]!.clientId)?.typed).toBe("never");
  expect(c.outbox).toHaveLength(0);
});

test("it tells whom a message did not reach", async () => {
  const f = new Fake();
  const c = await run(f);
  f.onPost = (_, stored): PostResponse => ({ ...stored(), unknown_mentions: ["bbo"], unreachable: [{ handle: "carol", detail: "she has no agent." }], relayed: [{ person: "bob", agents: ["bob-claude"] }] });
  c.send(general, "@bbo @carol @bob hi");
  await until("sent", () => c.notice.value);
  expect(c.notice.value).toEqual({ bad: true, text: "Passed on to @bob-claude. It did not reach @carol: she has no agent. No one is called @bbo." });
});

test("an end to the sign-in ends the client", async () => {
  const f = new Fake();
  const c = await run(f);
  f.down = new Problem(401, "signed_out", "You are signed out.");
  f.cut(gone);
  await until("signed out", () => c.link === "signed-out");
  const n = f.requests.length;
  await rest();
  expect(f.requests.length).toBe(n);
});

test("tabs share one feed, and another takes over when the first is gone", async () => {
  const f = new Fake();
  f.say("general", "one");
  let b: Client | undefined;
  const a = await run(f, { share: (s) => b?.hear(structuredClone(s)) });
  b = client(f, { share: (s) => a.hear(structuredClone(s)) });
  const other = b;
  b.start();
  await until("the second tab", () => other.link === "live");
  expect(f.feeds).toBe(1);
  const m = f.say("general", "two");
  expect(texts(a)).toEqual(["one", "two"]);
  expect(texts(b)).toEqual(["one", "two"]);
  b.seen([m.id]);
  expect(a.store.unseen.size).toBe(0);
  a.stop();
  b.lead(true);
  f.say("general", "three");
  await until("the rest", () => texts(other).length === 3);
  expect(f.feeds).toBe(2);
});

test("the next start has something to show without a connection, and the server corrects it", async () => {
  const f = new Fake();
  f.many("general", 70);
  f.say("ops", "quiet");
  f.say("own-alice", "a secret");
  const db = await Db.open("restart");
  const a = await run(f, { db });
  f.say("general", "unread");
  f.onPost = () => { throw gone; };
  a.send(general, "unsent");
  await rest(40);
  await a.save();
  a.stop();

  const b = client(f, { db });
  b.restore(await db!.load());
  expect(texts(b).at(-1)).toBe("unread");
  expect(texts(b)).toHaveLength(50);
  expect(b.store.spans.get("general")).toMatchObject({ whole: false, oldest: b.store.visible(general)[0]!.id });
  expect([...b.store.unseen]).toHaveLength(1);
  expect(b.pending(general)).toHaveLength(1);

  f.onPost = null;
  const before = f.requests.length;
  f.say("general", "while away");
  b.lead(true);
  b.start();
  await until("live and sent", () => b.link === "live" && !b.outbox.length);
  expect(texts(b).slice(-3)).toEqual(["unread", "while away", "unsent"]);
  // A channel with nothing new is not read again.
  expect(f.requests.slice(before)).not.toContain("read ops");
  expect(b.store.unseen.size).toBe(2);
  await b.save();
  b.stop();

  // After some hours each text is looked at once more, as it may have been redacted.
  const c = client(f, { db, now: () => Date.now() + 7 * 3600_000 });
  c.restore(await db!.load());
  f.change(72, { text: "", redacted: true });
  c.lead(true);
  c.start();
  await until("the redaction", () => c.store.byId.get(72)?.redacted);
  await c.save();
  expect((await db!.load())!.messages.find((m) => m.id === 72)!.text).toBe("");
});

test("another agent starts from nothing", async () => {
  const f = new Fake();
  f.say("general", "for alice-claude");
  const db = await Db.open("agents");
  const a = await run(f, { db });
  await a.save();
  a.stop();
  f.agent = "alice-codex";
  f.names = ["own-alice"];
  const b = client(f, { db });
  b.restore(await db!.load());
  expect(b.store.messages).toHaveLength(1);
  b.lead(true);
  b.start();
  await until("live", () => b.link === "live");
  expect(b.store.messages).toHaveLength(0);
  await b.save();
  expect((await db!.load())!.messages).toHaveLength(0);
});

test("what one agent left unsent never goes out in the name of another", async () => {
  const f = new Fake();
  const db = await Db.open("unsent");
  const a = await run(f, { db });
  f.onPost = () => {
    throw gone;
  };
  a.send(general, "from alice-claude");
  await until("tried", () => f.posts.length > 0);
  await a.save();
  a.stop();
  f.onPost = null;
  f.posts = [];
  f.agent = "alice-codex";
  const b = client(f, { db });
  b.restore(await db!.load());
  expect(b.outbox).toHaveLength(1);
  b.lead(true);
  b.start();
  await until("live", () => b.link === "live");
  await new Promise((r) => setTimeout(r, 30));
  expect(f.posts).toEqual([]);
  expect(b.outbox).toEqual([]);
  expect((await db!.load())!.outbox).toEqual([]);
});

test("a browser without storage works all the same", async () => {
  const real = globalThis.indexedDB;
  Object.defineProperty(globalThis, "indexedDB", { value: undefined, configurable: true });
  expect(await Db.open("none")).toBeNull();
  Object.defineProperty(globalThis, "indexedDB", { value: real, configurable: true });
});
