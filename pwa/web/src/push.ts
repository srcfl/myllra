// Notifications on this device. The browser makes the subscription, the gateway seals it into one of
// the agent's webhooks at Myllra, and this keeps the two in step: a browser may drop or change a
// subscription without a word, and a webhook can be removed elsewhere.

import { signal } from "@preact/signals";
import { kept, session } from "./app";
import { ask, Problem } from "./net/api";

export interface Prefs {
  mentions: boolean;
  replies: boolean;
  asks: boolean;
  own: boolean;
  follow: boolean;
  external: boolean;
  hide_text: boolean;
}

const standard: Prefs = { mentions: true, replies: true, asks: true, own: false, follow: false, external: false, hide_text: false };

function readPrefs(): Prefs {
  try {
    return { ...standard, ...JSON.parse(kept.get("push prefs") ?? "{}") };
  } catch {
    return standard;
  }
}

export const prefs = signal<Prefs>(readPrefs());
export const push = signal<{ on: boolean; busy: boolean; problem: string }>({ on: kept.get("push") === "on", busy: false, problem: "" });

export const supported = "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;

const bytes = (key: string) => Uint8Array.from(atob(key.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
const sameKey = (sub: PushSubscription, key: string) => {
  const has = sub.options?.applicationServerKey;
  // A browser that does not tell which key it was made with is trusted.
  return !has || bytes(key).join() === new Uint8Array(has).join();
};

async function subscription(key: string): Promise<PushSubscription> {
  const { pushManager } = await navigator.serviceWorker.ready;
  const now = await pushManager.getSubscription();
  if (now && sameKey(now, key)) return now;
  await now?.unsubscribe();
  return pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: bytes(key) });
}

async function tell(sub: PushSubscription, hello: boolean) {
  await ask(session(), "/push/subscribe", { subscription: sub.toJSON(), prefs: prefs.value, hello });
  kept.set("push", "on");
  kept.set("push at", sub.endpoint);
}

/** Another device that the same agent's messages are told on. */
export interface Device {
  session: string;
  since: string;
  works: boolean;
}

export const others = signal<Device[]>([]);

async function status(): Promise<{ key: string; on: boolean; others: Device[] }> {
  const s = await (await ask(session(), "/push/status")).json();
  others.value = s.others;
  return s;
}

/** Looks which other devices there are. Not knowing is no problem to speak of. */
export const loadOthers = () => status().then(() => {}, () => {});

/** Ends the notifications of another device, such as one that was lost. */
export const turnOffOther = (d: Device) =>
  working(async () => {
    await ask(session(), "/push/unsubscribe", { session: d.session });
    others.value = others.value.filter((x) => x !== d);
    return push.value.on;
  });

async function working(f: () => Promise<boolean>) {
  push.value = { ...push.value, busy: true, problem: "" };
  try {
    push.value = { on: await f(), busy: false, problem: "" };
  } catch (e) {
    const problem = e instanceof Problem ? e.message : `The browser did not turn notifications on: ${(e as Error).message}`;
    push.value = { ...push.value, busy: false, problem };
  }
}

/** Turns notifications on. It must follow a tap: the browser asks the person. */
export const turnOn = () =>
  working(async () => {
    // First, and before anything is awaited: Safari takes the question only straight after the tap.
    const said = await Notification.requestPermission();
    if (said !== "granted") throw new Problem(0, "", "The browser does not allow notifications from this app. You can change that in its settings for this site.");
    await tell(await subscription((await status()).key), true);
    return true;
  });

export const turnOff = () =>
  working(async () => {
    await ask(session(), "/push/unsubscribe", {});
    await forget();
    return false;
  });

export function setPrefs(p: Partial<Prefs>) {
  prefs.value = { ...prefs.value, ...p };
  kept.set("push prefs", JSON.stringify(prefs.value));
  if (!push.value.on) return;
  void working(async () => {
    await tell(await subscription((await status()).key), false);
    return true;
  });
}

/** At each start: sets up again what is missing. Nothing here asks the person anything. */
export async function repair() {
  if (!supported || kept.get("push") !== "on") return;
  if (Notification.permission !== "granted") {
    push.value = { on: false, busy: false, problem: Notification.permission === "denied" ? "The browser no longer allows notifications from this app." : "" };
    return;
  }
  try {
    const now = await status();
    const sub = await subscription(now.key);
    if (!now.on || sub.endpoint !== kept.get("push at")) await tell(sub, false);
    push.value = { on: true, busy: false, problem: "" };
  } catch (e) {
    if (!(e instanceof Problem && e.transient)) push.value = { on: false, busy: false, problem: "Notifications stopped working here. Turn them on again." };
  }
}

/** Forgets the browser's side. */
export async function forget() {
  kept.set("push", null);
  kept.set("push at", null);
  if (!supported) return;
  const worker = await navigator.serviceWorker.getRegistration();
  await (await worker?.pushManager.getSubscription())?.unsubscribe();
}

/** Takes away the notes of messages that have been seen in the app. */
export async function tidy(seen: (id: number) => boolean) {
  const worker = supported && push.value.on ? await navigator.serviceWorker.getRegistration() : undefined;
  for (const n of (await worker?.getNotifications?.()) ?? []) {
    if (n.tag === "summary" || (n.tag[0] === "m" && seen(Number(n.tag.slice(1))))) n.close();
  }
}
