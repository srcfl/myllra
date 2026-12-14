import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { client, kept, pathOf, touch } from "../app";
import type { Message } from "../net/types";
import type { Target } from "../store/store";
import { oneLine, said } from "./markup";
import { nameOf } from "./message";

const placeholder = (t: Target, own: boolean) =>
  t.kind === "all" ? "Pick a message to answer" : own ? "Message all your agents" : t.kind === "channel" ? `Message #${t.name}` : t.kind === "agent" ? `Message your agent ${t.name}` : `Message ${t.name}, through their agent`;

/** The names that fit what stands before the cursor, after an @. */
function names(before: string): { at: number; list: { name: string; about: string }[] } | null {
  const m = /(?:^|[\s([{"',;:])@([a-z0-9-]*)$/i.exec(before);
  const s = client.value?.store;
  if (!m || !s) return null;
  const typed = m[1]!.toLowerCase();
  const list: { name: string; about: string }[] = [];
  for (const p of s.persons) {
    list.push({ name: p.handle, about: p.name });
    for (const a of p.agents) list.push({ name: a.handle, about: a.description || `${p.handle}'s agent` });
  }
  const found = list.filter((x) => x.name.includes(typed) && x.name !== typed).sort((a, b) => Number(b.name.startsWith(typed)) - Number(a.name.startsWith(typed)) || (a.name < b.name ? -1 : 1));
  return found.length ? { at: before.length - typed.length, list: found.slice(0, 6) } : null;
}

export function Composer({ target, own, reply, onReply, onSent, box }: {
  target: Target;
  own: boolean;
  reply: Message | null;
  onReply: (m: Message | null) => void;
  onSent: () => void;
  box: { current: HTMLTextAreaElement | null };
}) {
  const draft = "draft " + pathOf(target);
  const [text, setText] = useState(() => kept.get(draft) ?? "");
  const [ask, setAsk] = useState(false);
  const [problem, setProblem] = useState("");
  const [offer, setOffer] = useState<ReturnType<typeof names>>(null);
  const [pick, setPick] = useState(0);
  const cursor = useRef<number | null>(null);

  useEffect(() => kept.set(draft, text || null), [text]);
  useLayoutEffect(() => {
    const el = box.current!;
    el.style.height = "auto";
    el.style.height = Math.min(el.scrollHeight, innerHeight * 0.4) + "px";
    if (cursor.current !== null) {
      el.setSelectionRange(cursor.current, cursor.current);
      cursor.current = null;
    }
  }, [text]);

  const send = () => {
    const bad = client.value!.send(target, text, { ask, ...(reply ? { replyTo: reply.id } : {}) });
    setProblem(bad);
    if (bad) return;
    setText("");
    setAsk(false);
    onReply(null);
    onSent();
    box.current?.focus();
  };
  const take = (name: string) => {
    const el = box.current!;
    const head = text.slice(0, offer!.at) + name + " ";
    cursor.current = head.length;
    setText(head + text.slice(el.selectionStart).replace(/^ /, ""));
    setOffer(null);
    el.focus();
  };
  const keys = (e: KeyboardEvent) => {
    if (e.isComposing) return;
    if (offer) {
      const n = offer.list.length;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        setPick((pick + (e.key === "ArrowDown" ? 1 : n - 1)) % n);
        return;
      }
      if (e.key === "Tab" || (e.key === "Enter" && !e.shiftKey)) {
        e.preventDefault();
        take(offer.list[pick]!.name);
        return;
      }
    }
    if (e.key === "Escape") {
      e.stopPropagation();
      if (offer) setOffer(null);
      else if (reply) onReply(null);
      else box.current!.blur();
    }
    // On a phone Enter starts a new line: its keyboard has no other way to.
    else if (e.key === "Enter" && !e.shiftKey && (!touch || e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      send();
    }
  };
  const shut = target.kind === "all" && !reply;
  return (
    <form class="composer" onSubmit={(e) => (e.preventDefault(), send())}>
      {offer && (
        <ul class="offer" role="listbox" id="names">
          {offer.list.map((x, i) => (
            <li role="option" aria-selected={i === pick} onPointerDown={(e) => (e.preventDefault(), take(x.name))}><b>@{x.name}</b> <span class="dim">{oneLine(x.about)}</span></li>
          ))}
        </ul>
      )}
      {reply && (
        <div class="replying">
          <span>↳ <b>{nameOf(reply.author)}</b> {oneLine(said(reply)).slice(0, 120)}</span>
          <button type="button" class="icon" aria-label="Do not answer it" onClick={() => onReply(null)}>✕</button>
        </div>
      )}
      {problem && <p class="bad" role="alert">{problem}</p>}
      <div class="line">
        <button type="button" class="ask" aria-pressed={ask} title="An ask: someone should take this on" disabled={shut} onClick={() => setAsk(!ask)}>ASK</button>
        <textarea
          ref={box}
          rows={1}
          value={text}
          readOnly={shut}
          placeholder={reply ? "Your answer" : placeholder(target, own)}
          aria-label="Message"
          enterkeyhint={touch ? "enter" : "send"}
          autocapitalize="sentences"
          onInput={(e) => {
            const el = e.currentTarget;
            setText(el.value);
            setProblem("");
            setOffer(names(el.value.slice(0, el.selectionStart)));
            setPick(0);
          }}
          onKeyDown={keys}
          onBlur={() => setOffer(null)}
        />
        <button class="send" aria-label="Send" disabled={shut || !text.trim()} onPointerDown={(e) => e.preventDefault()}>↵</button>
      </div>
    </form>
  );
}
