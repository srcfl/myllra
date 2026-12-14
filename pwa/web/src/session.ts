// From the start of the app to its end: the client, the tabs, and what the browser says of the page.

import { effect } from "@preact/signals";
import { client, go, kept, phase, session } from "./app";
import { ask, httpServer, Problem } from "./net/api";
import { loadOptions, options } from "./options";
import { forget, repair, tidy } from "./push";
import { Client } from "./store/client";
import { Db } from "./store/db";
import { Tabs } from "./tabs";

let db: Db | null = null;

export async function begin() {
  const opened = Db.open().then(async (db) => {
    // What is left of someone who is gone from here goes too.
    if (!kept.get("signed in")) await db?.clear();
    return db;
  });
  // A sign-in that ran out leaves the cache: what was not sent goes out once the same agent is back.
  const returning = kept.get("signing in") || (kept.get("signed in") && !kept.get("signed out"));
  // Someone who was never here sees the way in at once, while the server is asked.
  if (!returning) {
    phase.value = "out";
    await loadOptions();
    if (options.value && !options.value.signed_in) return;
  }
  db = await opened;
  const saved = returning ? await db?.load() : null;
  const tabs = new Tabs();
  const c = new Client(httpServer(session()), { db, share: tabs.share });
  c.restore(saved ?? null);
  client.value = c;

  let badge = -1;
  effect(() => {
    c.tick.value;
    if (c.link === "signed-out") {
      phase.value = "out";
      kept.set("signed out", "1");
      kept.set("signing in", null);
    } else if (c.store.me) {
      phase.value = "in";
      if (location.pathname === "/sign-in") go("/", true);
      if (c.link === "live") {
        // The handle, so that what one agent left half written is not shown to another.
        const now = c.store.me.agent.handle;
        const before = kept.get("signed in");
        if (before !== now) {
          if (before) dropDrafts();
          kept.set("signed in", now);
          const { owner, agent } = c.store.me;
          if (!agent.is_default && owner.default_agent)
            c.notice.value = { text: `You signed in as ${agent.handle}. Messages to @${owner.handle} reach ${owner.default_agent}, so you are not told of those here. Settings says more.`, bad: true };
        }
        kept.set("signing in", null);
        kept.set("signed out", null);
      }
    }
    const n = c.store.unreadForMe();
    if (n !== badge && phase.peek() === "in") {
      badge = n;
      const nav = navigator as { setAppBadge?: (n: number) => Promise<void>; clearAppBadge?: () => Promise<void> };
      (n ? nav.setAppBadge?.(n) : nav.clearAppBadge?.())?.catch(() => {});
      void tidy((id) => c.store.byId.has(id) && !c.store.unseen.has(id)).catch(() => {});
    }
  });

  tabs.join(c);
  c.start();

  let hiddenAt = 0;
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      hiddenAt = Date.now();
      void c.save();
      return;
    }
    tabs.check();
    c.resume(hiddenAt ? Date.now() - hiddenAt : 0);
  });
  window.addEventListener("pageshow", (e) => e.persisted && c.resume(Infinity));
  addEventListener("online", () => c.online());
  setInterval(() => !document.hidden && tabs.check(), 20_000);
  // Once, when the app is live: notifications that stopped working are set up again.
  let repaired = false;
  effect(() => {
    c.tick.value;
    if (repaired || c.link !== "live") return;
    repaired = true;
    void repair();
  });
}

function dropDrafts() {
  try {
    for (const k of Object.keys(localStorage)) if (k.startsWith("draft ")) localStorage.removeItem(k);
  } catch {}
}

/**
 * Signs out, and leaves nothing of the person's on the device. Only the gateway can end the sign-in,
 * so without a connection nothing happens, and the answer says why.
 */
export async function leave(): Promise<string> {
  try {
    await ask(session(), "/auth/logout", {});
  } catch (e) {
    if (!(e instanceof Problem && e.signedOut)) return `You are still signed in: ${(e as Error).message}`;
  }
  client.value?.stop();
  await forget().catch(() => {});
  await db?.clear();
  const { device, theme } = { device: kept.get("device"), theme: kept.get("theme") };
  try {
    localStorage.clear();
  } catch {}
  kept.set("device", device);
  kept.set("theme", theme);
  (navigator as { clearAppBadge?: () => Promise<void> }).clearAppBadge?.().catch(() => {});
  location.replace("/sign-in");
  return "";
}
