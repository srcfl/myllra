import { describe, expect, test } from "vitest";
import { everything, keepInMemory, Store, type Target } from "../src/store/store";
import type { Message } from "../src/net/types";
import { alice, bob, by, Fake, noon, session } from "./fake";

const general: Target = { kind: "channel", name: "general" };

async function filled(f: Fake) {
  const s = new Store();
  s.me = await f.me();
  s.persons = [alice, bob];
  s.setChannels(await f.channels());
  for (const c of f.names) s.takeNewest(c, await f.read(c, { limit: 50 }), 50, noon);
  return s;
}
const texts = (list: Message[]) => list.map((m) => m.text);

test("what each conversation holds", async () => {
  const f = new Fake();
  f.say("general", "for everyone");
  const q = f.say("ops", "@alice-codex run the tests", { author: by("alice-claude") });
  f.say("ops", "they pass", { author: by("alice-codex"), reply_to: q.id });
  f.say("own-alice", "@bob lunch?", { author: by("alice-claude", session) });
  f.say("own-alice", "@alice-claude at noon", { relayed_from: { channel: "own-bob", message_id: 9 } });
  f.say("ops", "a hook", { author: { kind: "hook", name: "ci", owner: "bob" } });
  const s = await filled(f);
  expect(texts(s.visible(everything))).toHaveLength(6);
  expect(texts(s.visible(general))).toEqual(["for everyone"]);
  expect(texts(s.visible({ kind: "agent", name: "alice-codex" }))).toEqual(["@alice-codex run the tests", "they pass"]);
  expect(texts(s.visible({ kind: "person", name: "bob" }))).toEqual(["@bob lunch?", "@alice-claude at noon"]);
});

test("the list of conversations, and what is unread in it", async () => {
  const f = new Fake();
  f.say("general", "old");
  const s = await filled(f);
  const rows = () => s.conversations(noon).map((c) => `${c.kind} ${c.label}${c.unread ? ` ${c.unread}` : ""}${c.named ? "!" : ""}${c.quiet ? " quiet" : ""}`);
  expect(rows()).toEqual(["all All traffic", "channel own", "channel general", "channel ops quiet", "agent alice-claude", "agent alice-codex", "person bob"]);
  for (const m of [f.say("general", "new"), f.say("own-alice", "@alice-claude hi @alice-claude"), f.say("general", "mine", { author: by("alice-claude", session) })]) s.takeEvent(m);
  expect(rows()).toEqual(["all All traffic 2!", "channel own 1!", "channel general 1", "channel ops quiet", "agent alice-claude 1!", "agent alice-codex", "person bob 1!"]);
  expect(s.unreadForMe()).toBe(1);
});

test("a message that did not change keeps its identity, and one that did is replaced", async () => {
  const f = new Fake();
  const ask = f.say("general", "who?", { ask: true });
  const s = await filled(f);
  const before = s.messages;
  expect(s.add([{ ...ask }])).toBe(false);
  expect(s.messages).toBe(before);
  const claim = { message_id: ask.id, agent: "bob-claude", owner: "bob", session: "x", state: "held" as const, claimed_at: "", expires_at: "", done_at: null, outcome_id: null };
  expect(s.add([{ ...ask, claim }])).toBe(true);
  expect(s.messages).not.toBe(before);
  expect(before[0]!.claim).toBeNull();
  expect(s.byId.get(ask.id)!.claim?.state).toBe("held");
});

test("a stale event brings back neither a redacted text nor a trimmed message", async () => {
  const f = new Fake();
  const m = f.say("general", "a secret");
  f.change(m.id, { redacted: true, text: "" });
  const s = await filled(f);
  expect(s.takeEvent(m)).toBe(true);
  expect(texts(s.messages)).toEqual([""]);
});

test("a channel that is gone takes its messages along", async () => {
  const f = new Fake();
  f.say("general", "stays");
  f.say("ops", "goes");
  const s = await filled(f);
  f.names = ["general", "own-alice"];
  s.setChannels(await f.channels());
  expect(texts(s.messages)).toEqual(["stays"]);
  expect(s.takeEvent(f.say("ops", "more"))).toBe(false);
  expect(s.messages).toHaveLength(1);
});

describe("pages", () => {
  test("a gap drops what lies below it", async () => {
    const f = new Fake();
    f.many("general", 10);
    const s = await filled(f);
    f.many("general", 100, "new");
    s.takeNewest("general", await f.read("general", { limit: 50 }), 50, noon);
    expect(s.messages).toHaveLength(50);
    expect(s.spans.get("general")).toMatchObject({ oldest: 61, newest: 110, whole: false });
  });
  test("all traffic begins where every channel is loaded", async () => {
    const f = new Fake();
    f.many("ops", 5);
    f.many("general", 80);
    const s = await filled(f);
    expect(s.visible(everything)[0]!.id).toBe(36);
    expect(s.shallowest()).toEqual({ name: "general", floor: 36 });
    s.takeOlder("general", await f.read("general", { before: 36, limit: 50 }), 50);
    expect(s.visible(everything)).toHaveLength(85);
  });
  test("memory is bounded, and the span says so", async () => {
    const f = new Fake();
    f.many("general", 1);
    const s = await filled(f);
    for (let i = 0; i < keepInMemory * 1.2; i++) s.takeEvent(f.say("general", "x", { silent: true }));
    expect(s.messages.length).toBeLessThanOrEqual(keepInMemory * 1.1 + 1);
    expect(s.spans.get("general")).toMatchObject({ oldest: s.messages[0]!.id, whole: false });
  });
  test("while someone reads further back, nothing goes", async () => {
    const f = new Fake();
    f.many("general", 1);
    const s = await filled(f);
    s.readingBack = true;
    for (let i = 0; i < keepInMemory * 1.2; i++) s.takeEvent(f.say("general", "x", { silent: true }));
    expect(s.messages[0]!.id).toBe(1);
    s.readingBack = false;
    s.takeEvent(f.say("general", "x", { silent: true }));
    expect(s.messages).toHaveLength(keepInMemory);
  });
});
