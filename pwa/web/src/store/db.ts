// What the app keeps on the device: who signed in, the channels and people, the newest messages with
// their text, and what was written but not sent. It holds no key and no token: those are in a cookie
// that no script can read. Signing out deletes it.

import type { Channel, Me, Message, Person } from "../net/types";
import type { Pending } from "./client";
import type { Span, Store } from "./store";

/** At most this many messages, and of each channel, as tui/chat keeps. */
const keepAll = 1000;
const keepEach = 50;

type SavedSpan = Pick<Span, "oldest" | "newest" | "whole" | "checked">;

export interface State {
  me: Me;
  persons: Person[];
  channels: Channel[];
  spans: Record<string, SavedSpan>;
  top: number;
  unseen: number[];
}

export interface Saved {
  state: State | null;
  messages: Message[];
  outbox: Pending[];
}

const done = <T>(r: IDBRequest<T>) =>
  new Promise<T>((ok, bad) => {
    r.onsuccess = () => ok(r.result);
    r.onerror = () => bad(r.error);
  });

/**
 * Ends a transaction that has all its requests. Said outright, as a browser may drop one it still
 * waits to hear more of when the page goes: the last save is made just as the app is put away.
 */
const complete = (t: IDBTransaction) =>
  new Promise<void>((ok, bad) => {
    t.oncomplete = () => ok();
    t.onerror = t.onabort = () => bad(t.error);
    t.commit();
  });

/** Every method survives a browser that gives no storage: the app then only starts slower. */
export class Db {
  /** The messages as they were last written, or null when this tab does not know what is there. */
  private stored: Map<number, Message> | null = null;

  private constructor(private readonly db: IDBDatabase) {}

  static async open(name = "myllra"): Promise<Db | null> {
    try {
      const r = indexedDB.open(name, 1);
      r.onupgradeneeded = () => {
        r.result.createObjectStore("state");
        r.result.createObjectStore("messages", { keyPath: "id" });
        r.result.createObjectStore("outbox", { keyPath: "clientId" });
      };
      const db = await done(r);
      // Another tab signs out, and deletes it all.
      db.onversionchange = () => db.close();
      return new Db(db);
    } catch {
      return null;
    }
  }

  async load(): Promise<Saved | null> {
    try {
      const t = this.db.transaction(["state", "messages", "outbox"]);
      const [state, messages, outbox] = await Promise.all([
        done<State | undefined>(t.objectStore("state").get("now")),
        done<Message[]>(t.objectStore("messages").getAll()),
        done<Pending[]>(t.objectStore("outbox").getAll()),
      ]);
      return { state: state ?? null, messages, outbox };
    } catch {
      return null;
    }
  }

  /** Another tab may have written: the next save writes everything. */
  forget() {
    this.stored = null;
  }

  async save(s: Store) {
    const { keep, spans } = choose(s);
    const before = this.stored;
    try {
      const t = this.db.transaction(["state", "messages"], "readwrite");
      const messages = t.objectStore("messages");
      if (!before) messages.clear();
      for (const m of keep.values()) if (before?.get(m.id) !== m) messages.put(m);
      if (before) for (const id of before.keys()) if (!keep.has(id)) messages.delete(id);
      const state: State = { me: s.me!, persons: s.persons, channels: s.channels ?? [], spans, top: s.top, unseen: [...s.unseen].filter((id) => keep.has(id)) };
      t.objectStore("state").put(state, "now");
      this.stored = keep;
      await complete(t);
    } catch {
      this.stored = null;
    }
  }

  async keepPending(p: Pending) {
    try {
      const t = this.db.transaction("outbox", "readwrite");
      t.objectStore("outbox").put(p);
      await complete(t);
    } catch {}
  }

  async dropPending(clientId: string) {
    try {
      const t = this.db.transaction("outbox", "readwrite");
      t.objectStore("outbox").delete(clientId);
      await complete(t);
    } catch {}
  }

  async clear() {
    this.stored = null;
    try {
      const t = this.db.transaction(["state", "messages", "outbox"], "readwrite");
      for (const name of t.objectStoreNames) t.objectStore(name).clear();
      await complete(t);
    } catch {}
  }

  close() {
    this.db.close();
  }
}

/** The messages to keep, and spans that start after what is left out, so that no gap is hidden. */
export function choose(s: Store): { keep: Map<number, Message>; spans: Record<string, SavedSpan> } {
  const keep = new Map<number, Message>();
  const have = new Map<string, number>();
  const skipped = new Map<string, number>();
  for (let i = s.messages.length - 1; i >= 0; i--) {
    const m = s.messages[i]!;
    const n = have.get(m.channel) ?? 0;
    if (n >= keepEach || keep.size >= keepAll || skipped.has(m.channel)) {
      if (!skipped.has(m.channel)) skipped.set(m.channel, m.id);
      continue;
    }
    have.set(m.channel, n + 1);
    keep.set(m.id, m);
  }
  const spans: Record<string, SavedSpan> = {};
  for (const [name, sp] of s.spans) {
    if (!sp.loaded) continue;
    const gap = skipped.get(name);
    spans[name] = { oldest: gap ? Math.max(sp.oldest, gap + 1) : sp.oldest, newest: sp.newest, whole: sp.whole && !gap, checked: sp.checked };
  }
  return { keep, spans };
}
