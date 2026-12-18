import { useEffect, useState } from "preact/hooks";
import { client, follow, go, layer, pathOf, phase, route, update } from "../app";
import type { Message } from "../net/types";
import type { Conversation } from "../store/store";
import { lazy } from "./lazy";
import { colour, oneLine, said } from "./markup";
import { nameOf } from "./message";
import { Live, Talk } from "./talk";

const SignIn = lazy(() => import("./signin").then((m) => m.SignIn));
const Settings = lazy(() => import("./settings").then((m) => m.Settings));
const Asks = lazy(() => import("./asks").then((m) => m.Asks));
const Jump = lazy(() => import("./jump").then((m) => m.Jump));
const Keys = lazy(() => import("./jump").then((m) => m.Keys));

const wide = matchMedia("(min-width: 800px)");

/** The newest message known of each channel, so that the list says what is going on. */
function newest(messages: Message[]): Map<string, Message> {
  const last = new Map<string, Message>();
  for (let i = messages.length - 1; i >= 0 && i > messages.length - 600; i--) if (!last.has(messages[i]!.channel)) last.set(messages[i]!.channel, messages[i]!);
  return last;
}

function Entry({ c, here, last }: { c: Conversation; here: boolean; last: Message | undefined }) {
  const mark = c.kind === "agent" ? <i class={`h${colour(c.name)}`}>◆</i> : c.kind === "person" ? <i>●</i> : c.kind === "all" ? <i>≡</i> : c.own ? <i>⌂</i> : <i>#</i>;
  return (
    <li>
      <a href={pathOf(c)} class={`entry${here ? " here" : ""}${c.quiet ? " quiet" : ""}${c.unread ? " unread" : ""}`} aria-current={here ? "page" : undefined}>
        {mark}<span class="name">{oneLine(c.label)}</span>
        <span class="about">{last && !last.redacted ? `${nameOf(last.author)}: ${oneLine(said(last)).slice(0, 90)}` : oneLine(c.about)}</span>
        {c.unread > 0 && <b class={c.named ? "count named" : "count"}>{c.unread > 99 ? "99+" : c.unread}</b>}
      </a>
    </li>
  );
}

function Chats({ list, path }: { list: Conversation[]; path: string }) {
  const last = newest(client.value!.store.messages);
  const rows = (of: Conversation[]) => <ul>{of.map((c) => <Entry key={c.kind + c.name} c={c} here={pathOf(c) === path} last={c.kind === "channel" ? last.get(c.name) : undefined} />)}</ul>;
  const group = (title: string, of: Conversation[]) => of.length > 0 && <><h2>{title}</h2>{rows(of)}</>;
  return (
    <nav class="chats" aria-label="Conversations">
      <header class="top"><h1><Mark />Myllra</h1><Live /></header>
      <div class="scroll">
        {rows(list.filter((c) => c.kind === "all" || c.kind === "channel"))}
        {group("your agents", list.filter((c) => c.kind === "agent"))}
        {group("people", list.filter((c) => c.kind === "person"))}
      </div>
      <footer class="hints"><button onClick={() => (layer.value = "jump")}><kbd>Ctrl K</kbd> jump</button><button onClick={() => (layer.value = "keys")}><kbd>?</kbd> keys</button><a href="/asks">asks</a><a href="/settings">me</a></footer>
    </nav>
  );
}

export const Mark = () => (
  <svg class="mark" viewBox="0 0 64 64" aria-hidden="true"><path d="M17 20Q23 30 32 34M47 20Q41 30 32 34M32 34V51M17 20L13 12M47 20L51 12" /><circle cx="17" cy="20" r="5" /><circle cx="47" cy="20" r="5" /><circle cx="32" cy="51" r="4.6" /><circle class="hub" cx="32" cy="34" r="7.5" /></svg>
);

function Tabs({ view, unread }: { view: string; unread: number }) {
  const tab = (path: string, name: string, on: boolean, n = 0) => <a href={path} aria-current={on ? "page" : undefined}>{name}{n > 0 && <b class="count">{n > 99 ? "99+" : n}</b>}</a>;
  return <nav class="tabs" aria-label="Sections">{tab("/", "chats", view === "home", unread)}{tab("/all", "all", view === "all")}{tab("/asks", "asks", view === "asks")}{tab("/settings", "me", view === "settings")}</nav>;
}

function Notice() {
  const n = client.value?.notice;
  const now = n?.value;
  useEffect(() => {
    if (!now) return;
    const t = setTimeout(() => (n!.value = null), now.bad ? 12_000 : 6000);
    return () => clearTimeout(t);
  }, [now]);
  return now ? <div class={`toast${now.bad ? " warn" : ""}`} role="status">{oneLine(now.text)} <button class="icon" aria-label="Close" onClick={() => (n!.value = null)}>✕</button></div> : null;
}

export function App() {
  const c = client.value;
  c?.tick.value;
  const r = route.value;
  const [desk, setDesk] = useState(wide.matches);
  useEffect(() => {
    const f = () => setDesk(wide.matches);
    wide.addEventListener("change", f);
    return () => wide.removeEventListener("change", f);
  }, []);
  useEffect(() => {
    const f = (e: KeyboardEvent) => {
      if (phase.value !== "in" || e.defaultPrevented) return;
      const writing = e.target instanceof HTMLElement && e.target.matches("input, textarea, select");
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") layer.value = layer.value === "jump" ? "" : "jump";
      else if (writing || layer.value || e.ctrlKey || e.metaKey || e.altKey) return;
      else if (e.key === "/") layer.value = "jump";
      else if (e.key === "?") layer.value = "keys";
      else if (e.key === "n") next();
      else return;
      e.preventDefault();
    };
    addEventListener("keydown", f);
    return () => removeEventListener("keydown", f);
  }, []);

  if (phase.value === "out" || r.view === "sign-in") return <SignIn />;
  if (!c?.store.me) return <div class="splash"><Mark /><p>{c?.link === "offline" ? c.problem : "Connecting …"}</p></div>;

  // /own is the person's own channel, whatever it is called: a shortcut on the app's icon goes there.
  if (r.view === "own") {
    queueMicrotask(() => go(pathOf({ kind: "channel", name: c.store.me!.own_channel }), true));
    return null;
  }

  const list = c.store.conversations(Date.now());
  // The desktop always shows a conversation beside the list.
  const at = r.view === "talk" ? r : r.view === "home" && desk ? { target: { kind: "all" as const, name: "" }, message: undefined } : null;
  const path = at ? pathOf(at.target) : "";
  const view = r.view === "talk" ? (r.target.kind === "all" ? "all" : "talk") : r.view;
  document.title = (c.store.unseen.size ? `(${c.store.unseen.size}) ` : "") + "Myllra";
  return (
    <div class={`app at-${view}`} onClick={follow}>
      {desk ? <Chats list={list} path={path} /> : view === "home" && <main><Chats list={list} path={path} /></main>}
      {at && <Talk key={path} target={at.target} message={at.message} row={list.find((x) => pathOf(x) === path)} />}
      {view === "settings" && <Settings />}
      {view === "asks" && <Asks />}
      {!desk && view !== "talk" && <Tabs view={view} unread={list[0]!.unread} />}
      {layer.value === "jump" && <Jump list={list} />}
      {layer.value === "keys" && <Keys />}
      <Notice />
      {update.value && <button class="toast ready" onClick={() => update.value?.()}>A new version is ready. Load it</button>}
    </div>
  );
}

/** To the next conversation with something unread, the ones that name the person first. */
function next() {
  const c = client.value!;
  const r = route.value;
  const here = r.view === "talk" ? pathOf(r.target) : "";
  const unread = c.store.conversations(Date.now()).filter((x) => x.unread && x.kind === "channel" && pathOf(x) !== here);
  const to = unread.find((x) => x.named) ?? unread[0];
  if (to) go(pathOf(to));
}
