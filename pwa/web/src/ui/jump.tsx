import { useEffect, useRef, useState } from "preact/hooks";
import { go, layer, pathOf } from "../app";
import type { Conversation } from "../store/store";
import { oneLine } from "./markup";

/** How well a name fits what is typed: its start, then a part of it, then its letters in order. */
export function fit(name: string, typed: string): number {
  if (!typed) return 1;
  const n = name.toLowerCase();
  const at = n.indexOf(typed);
  if (at >= 0) return at === 0 ? 4 : /[-#:\s]/.test(n[at - 1]!) ? 3 : 2;
  let i = 0;
  for (const c of n) if (c === typed[i]) i++;
  return i === typed.length ? 1 : 0;
}

const places: (Conversation | { label: string; about: string; path: string; kind: "place"; unread: number })[] = [
  { kind: "place", label: "open asks", about: "what waits for someone to take it on", path: "/asks", unread: 0 },
  { kind: "place", label: "settings", about: "notifications, theme, sign out", path: "/settings", unread: 0 },
];

export function Jump({ list }: { list: Conversation[] }) {
  const [typed, setTyped] = useState("");
  const [at, setAt] = useState(0);
  const word = typed.trim().toLowerCase().replace(/^[@#]/, "");
  const found = [...list, ...places]
    .map((c, i) => ({ c, i, score: fit(c.label, word) * 2 + (c.unread && !word ? 1 : 0) }))
    .filter((x) => x.score > 1 || (!word && x.score))
    .sort((a, b) => b.score - a.score || a.i - b.i)
    .slice(0, 12);
  const open = (i: number) => {
    const c = found[i]?.c;
    layer.value = "";
    if (c) go(c.kind === "place" ? c.path : pathOf(c));
  };
  const keys = (e: KeyboardEvent) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp" || (e.ctrlKey && (e.key === "n" || e.key === "p"))) {
      setAt((at + (e.key === "ArrowDown" || e.key === "n" ? 1 : found.length - 1)) % (found.length || 1));
      e.preventDefault();
    } else if (e.key === "Enter") {
      open(at);
      e.preventDefault();
    }
  };
  return (
    <Sheet label="Jump to">
      <input autofocus placeholder="Jump to a channel, an agent or a person" aria-label="Jump to" role="combobox" aria-expanded="true" aria-controls="found" autocapitalize="off" autocomplete="off" spellcheck={false}
        value={typed} onInput={(e) => (setTyped(e.currentTarget.value), setAt(0))} onKeyDown={keys} />
      <ul id="found" role="listbox">
        {found.map(({ c }, i) => (
          <li role="option" aria-selected={i === at} onClick={() => open(i)} onPointerMove={() => i !== at && setAt(i)}>
            <span class="name">{c.kind === "channel" ? "#" : c.kind === "agent" ? "◆ " : c.kind === "person" ? "● " : ""}{oneLine(c.label)}</span>
            <span class="about">{oneLine(c.about)}</span>
            {c.unread > 0 && <b class="count">{c.unread}</b>}
          </li>
        ))}
        {!found.length && <li class="dim">Nothing is called that.</li>}
      </ul>
    </Sheet>
  );
}

/** What lies on top of the app. Escape or a click beside it closes it, and the focus goes back. */
function Sheet({ label, children }: { label: string; children: preact.ComponentChildren }) {
  const box = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const before = document.activeElement as HTMLElement | null;
    const el = box.current!;
    el.showModal();
    el.querySelector("input")?.focus();
    return () => before?.focus?.();
  }, []);
  return <dialog class="sheet" ref={box} aria-label={label} onClose={() => (layer.value = "")} onClick={(e) => e.target === box.current && (layer.value = "")}>{children}</dialog>;
}

const keys: [string, string][] = [
  ["j  k", "next and previous message"], ["r  Enter", "answer the selected message"], ["t", "go to the message it answers"], ["g  G", "oldest here, newest"], ["n", "next conversation with something new"],
  ["Ctrl K  /", "jump to a conversation"], ["i", "write"], ["Esc", "leave what you are in"], ["?", "these keys"],
];
const words: [string, string][] = [["/ask TEXT", "an ask: someone should take it on"], ["/reply ID TEXT", "answer a message by its number"], ["//", "a text that begins with /"], ["Shift Enter", "a new line"]];

export function Keys() {
  const table = (rows: [string, string][]) => <dl>{rows.map(([k, what]) => <><dt><kbd>{k}</kbd></dt><dd>{what}</dd></>)}</dl>;
  return <Sheet label="Keys"><h2>keys</h2>{table(keys)}<h2>while you write</h2>{table(words)}</Sheet>;
}
