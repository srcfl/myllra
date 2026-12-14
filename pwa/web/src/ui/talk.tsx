import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "preact/hooks";
import { back, client, go, layer, pathOf, phase } from "../app";
import type { Message } from "../net/types";
import type { Link, Pending } from "../store/client";
import type { Conversation, Target } from "../store/store";
import { Composer } from "./composer";
import { clean, oneLine, said } from "./markup";
import { Divider, nameOf, Row, Text, together } from "./message";
import { dayName, sameDay } from "./when";

/** How many rows are in the page at first, and how many more each time the person nears the top. */
const firstRows = 80;
const moreRows = 60;

const links: Record<Link, [string, string]> = {
  starting: ["connecting", ""], connecting: ["connecting", ""], live: ["live", "ok"], polling: ["checking now and then", "ok"], offline: ["offline", "bad"], "signed-out": ["signed out", "bad"],
};

/** Whether the app is live, in a word and a colour. */
export function Live() {
  const c = client.value;
  c?.tick.value;
  const [word, tone] = links[c?.link ?? "starting"];
  return <span class={`link ${tone}`} role="status" title={c?.problem}><i />{word}</span>;
}

/** The app's keys, which do nothing while the person writes. */
const writing = (e: KeyboardEvent) => e.target instanceof HTMLElement && e.target.matches("input, textarea, select, [contenteditable]");

export function Talk({ target, message, row }: { target: Target; message?: number; row: Conversation | undefined }) {
  const c = client.value!;
  c.tick.value;
  const s = c.store;
  const list = s.visible(target);
  const pending = c.pending(target);
  const mine = useMemo(() => new Set(s.myNames()), [s.me, s.persons]);

  const scroller = useRef<HTMLDivElement>(null);
  const box = useRef<HTMLTextAreaElement>(null);
  const [rows, setRows] = useState(firstRows);
  const [selected, setSelected] = useState(0);
  const [reply, setReply] = useState<Message | null>(null);
  const [low, setLow] = useState(true);
  /** The first message that was new when the person came here, or that came while they looked away. */
  const fresh = useRef(0);
  const wanted = useRef(message ?? 0);

  const firstUnseen = s.unseen.size ? list.find((m) => s.unseen.has(m.id))?.id ?? 0 : 0;
  if (firstUnseen && (!fresh.current || (!s.unseen.has(fresh.current) && (document.hidden || !low)))) fresh.current = firstUnseen;

  // The rows in the page: the newest, and as far back as the person went. What is new always shows.
  let from = Math.max(0, list.length - rows);
  if (fresh.current) {
    const i = list.findIndex((m) => m.id === fresh.current);
    if (i >= 0 && i - 5 < from) from = Math.max(0, i - 5);
  }
  if (selected) {
    const i = list.findIndex((m) => m.id === selected);
    if (i >= 0 && i - 5 < from) from = Math.max(0, i - 5);
  }
  const shown = list.slice(from);
  const above = from > 0 ? "more" : c.above(target);

  useEffect(() => c.lookAt(target), []);

  // Said aloud by a screen reader: the newest message someone else wrote since the person came here.
  const heard = useRef("");
  const told = useRef(0);
  const last = list.at(-1);
  told.current ||= last?.id ?? 0;
  if (last && last.id > told.current && !s.wroteHere(last)) {
    told.current = last.id;
    heard.current = `${nameOf(last.author)}: ${oneLine(said(last)).slice(0, 200)}`;
  }

  /** Marks what the person has on the screen as seen. */
  const see = () => {
    const el = scroller.current;
    if (!el || document.hidden || !s.unseen.size) return;
    const end = el.getBoundingClientRect().bottom;
    const ids: number[] = [];
    const items = el.querySelectorAll<HTMLElement>("li[data-id]");
    let seen = false;
    for (let i = items.length - 1; i >= 0; i--) {
      seen ||= items[i]!.getBoundingClientRect().top < end - 8;
      if (seen) ids.push(Number(items[i]!.dataset.id));
    }
    c.seen(ids);
  };

  // The list hangs from its lower end (column-reverse), so older rows above move nothing. A new one
  // below would push up what the person reads higher up, so the scroll goes along with that. The
  // page still has the rows of the last time here: this is the first one on the screen.
  const held = useRef<{ row: Element; top: number } | null>(null);
  held.current = null;
  if (!low && scroller.current) {
    const top = scroller.current.getBoundingClientRect().top;
    for (const row of scroller.current.querySelectorAll("li[data-id]")) {
      const at = row.getBoundingClientRect();
      if (at.bottom <= top) continue;
      held.current = { row, top: at.top };
      break;
    }
  }
  useLayoutEffect(() => {
    const was = held.current;
    if (was?.row.isConnected) {
      const moved = was.row.getBoundingClientRect().top - was.top;
      if (moved) scroller.current!.scrollTop += moved;
    }
    see();
  });

  // Start where the new messages do, when they fill more than the screen.
  useLayoutEffect(() => {
    if (fresh.current && !wanted.current) scroller.current!.querySelector(".divider.fresh")?.scrollIntoView({ block: "start" });
    const visible = () => !document.hidden && see();
    document.addEventListener("visibilitychange", visible);
    return () => document.removeEventListener("visibilitychange", visible);
  }, []);

  const show = (id: number) => requestAnimationFrame(() => scroller.current?.querySelector(`li[data-id="${id}"]`)?.scrollIntoView({ block: "center" }));

  // A link to one message: read back to it, and show it.
  useEffect(() => {
    if (!message) return;
    wanted.current = message;
    let stay = true;
    void (async () => {
      for (let i = 0; i < 100 && stay && !s.spans.has(target.name); i++) await new Promise((r) => setTimeout(r, 100));
      if (!stay) return;
      if (await c.reach(target.name, message)) {
        if (!stay) return;
        setSelected(message);
        show(message);
      } else c.notice.value = { text: `Message ${message} is not here, or too far back.`, bad: true };
      history.replaceState(history.state, "", pathOf(target));
    })();
    return () => {
      stay = false;
    };
  }, [message]);

  const older = () => {
    if (from > 0) setRows(list.length - from + moreRows);
    else if (above === "more" || above === "failed") {
      setRows(shown.length + moreRows);
      void c.older(target);
    }
  };
  // A page too short to scroll could never ask for more.
  useEffect(() => {
    const el = scroller.current!;
    if (above === "more" && el.scrollHeight <= el.clientHeight + 200) older();
  });

  const onScroll = () => {
    const el = scroller.current!;
    const down = el.scrollTop > -60;
    if (down !== low) setLow(down);
    if (down && rows > firstRows * 3) setRows(firstRows);
    if (above === "more" && el.scrollHeight + el.scrollTop - el.clientHeight < 800) older();
    see();
  };
  const bottom = () => {
    fresh.current = 0;
    setSelected(0);
    scroller.current!.scrollTop = 0;
  };

  const on = useRef({
    select: (_: number) => {},
    reply: (_: Message) => {},
    jump: (_m: Message, _id: number) => {},
  }).current;
  on.select = (id) => {
    if (!getSelection()?.toString()) setSelected((now) => (now === id ? 0 : id));
  };
  on.reply = (m) => {
    setReply(m);
    // At once, or the first letters of a quick answer are taken as keys.
    box.current?.focus();
  };
  on.jump = (m, id) => {
    const parent = s.byId.get(id);
    if (parent && list.includes(parent)) {
      setSelected(id);
      show(id);
    } else go(pathOf({ kind: "channel", name: parent?.channel ?? m.channel }, id));
  };

  const move = (by: number) => {
    const at = list.findIndex((m) => m.id === selected);
    const next = list[at < 0 ? list.length - 1 : Math.min(Math.max(at + by, 0), list.length - 1)];
    if (!next) return;
    setSelected(next.id);
    if (at + by < 3) older();
    requestAnimationFrame(() => scroller.current?.querySelector(`li[data-id="${next.id}"]`)?.scrollIntoView({ block: "nearest" }));
  };
  const keys = useRef<(e: KeyboardEvent) => void>(() => {});
  keys.current = (e) => {
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || writing(e) || layer.value) return;
    const m = s.byId.get(selected);
    const acts: Record<string, () => void> = {
      j: () => move(1), ArrowDown: () => move(1), k: () => move(-1), ArrowUp: () => move(-1),
      G: bottom, End: bottom,
      g: () => scroller.current!.scrollTo({ top: -scroller.current!.scrollHeight }),
      i: () => box.current?.focus(), Enter: () => (m ? on.reply(m) : box.current?.focus()),
      r: () => (m ?? list.at(-1)) && on.reply(m ?? list.at(-1)!),
      t: () => m?.reply_to && on.jump(m, m.reply_to),
      Escape: () => setSelected(0),
    };
    const act = acts[e.key];
    if (!act || (e.key === "Enter" && (e.target as Element).closest?.("button, a"))) return;
    e.preventDefault();
    act();
  };
  useEffect(() => {
    const f = (e: KeyboardEvent) => keys.current(e);
    addEventListener("keydown", f);
    return () => removeEventListener("keydown", f);
  }, []);

  const swipe = useSwipe((id) => {
    const m = s.byId.get(id);
    if (m) on.reply(m);
  });

  const whereOf = (m: Message) => (target.kind === "channel" ? "" : m.channel === s.me?.own_channel ? "own" : "#" + oneLine(m.channel));
  const waiting = list.filter((m) => s.unseen.has(m.id)).length;
  return (
    <section class="talk" aria-label={row?.label ?? target.name}>
      <header class="top">
        <button class="icon back" aria-label="Back to the list" onClick={back}>‹</button>
        <h1>{row?.kind === "channel" && !row.own ? "#" : ""}{oneLine(row?.label ?? target.name)}</h1>
        <span class="about">{oneLine(row?.about ?? "")}</span>
        <Live />
      </header>
      <div class="scroll" ref={scroller} onScroll={onScroll} {...swipe}>
        <div class="inner">
          <div class="edge">
            {above === "start" ? (list.length ? "This is where it begins." : phase.value === "in" ? "Nothing here yet." : "")
              : above === "failed" ? <button onClick={older}>Older messages did not load. Try again</button>
              : above === "more" ? <button onClick={older}>Older messages</button>
              : "Loading …"}
          </div>
          <ol aria-label="Messages">
            {shown.map((m, i) => {
              const before = shown[i - 1];
              const day = !before || !sameDay(before.created_at, m.created_at);
              const isNew = m.id === fresh.current;
              return [
                day && <Divider key={"d" + m.id}>{dayName(m.created_at)}</Divider>,
                isNew && <Divider key={"n" + m.id} fresh>new</Divider>,
                <Row key={m.id} m={m} parent={m.reply_to === null ? undefined : s.byId.get(m.reply_to)} joined={!day && !isNew && !!before && together(before, m)}
                  where={whereOf(m)} selected={m.id === selected} mine={mine} on={on} />,
              ];
            })}
            {pending.map((p) => <Waiting key={p.clientId} p={p} mine={mine} onEdit={(p) => {
              box.current!.value = p.typed;
              box.current!.dispatchEvent(new Event("input", { bubbles: true }));
              box.current!.focus();
            }} />)}
          </ol>
        </div>
      </div>
      <p class="unseen" aria-live="polite">{heard.current}</p>
      {!low && <button class="down" onClick={bottom}>↓ {waiting ? `${waiting} new` : "newest"}</button>}
      <Composer target={target} own={!!row?.own} reply={reply} onReply={setReply} onSent={bottom} box={box} />
    </section>
  );
}

/** A message that the server has not confirmed. */
function Waiting({ p, mine, onEdit }: { p: Pending; mine: ReadonlySet<string>; onEdit: (p: Pending) => void }) {
  const c = client.value!;
  return (
    <li class="row pending">
      <header>
        <span class="from"><b class="who person">● {c.store.me?.owner.handle}</b>{p.ask && <b class="tag open">ASK</b>}</span>
        <span class={p.problem ? "bad" : "dim"}>{p.problem ? "✗ not sent" : c.link === "live" ? "◌ sending" : "◌ waits for a connection"}</span>
      </header>
      <Text text={clean(p.text)} mine={mine} />
      {p.problem && (
        <p class="bad">{p.problem} <button onClick={() => c.retry(p.clientId)}>Send again</button> <button onClick={() => {
          const back = c.takeBack(p.clientId);
          if (back) onEdit(back);
        }}>Change it</button></p>
      )}
    </li>
  );
}

/** A swipe to the right on a message answers it. */
function useSwipe(done: (id: number) => void) {
  const at = useRef<{ x: number; y: number; el: HTMLElement; far: boolean } | null>(null);
  const end = () => {
    const s = at.current;
    at.current = null;
    if (!s) return;
    s.el.style.transform = "";
    if (s.far) done(Number(s.el.dataset.id));
  };
  return {
    onTouchStart(e: TouchEvent) {
      const t = e.touches[0]!;
      const el = (e.target as Element).closest<HTMLElement>("li[data-id]");
      // The edge of the screen is the system's own way back.
      if (el && e.touches.length === 1 && t.clientX > 30 && !(e.target as Element).closest("pre")) at.current = { x: t.clientX, y: t.clientY, el, far: false };
    },
    onTouchMove(e: TouchEvent) {
      const s = at.current;
      if (!s) return;
      const x = e.touches[0]!.clientX - s.x;
      const y = Math.abs(e.touches[0]!.clientY - s.y);
      if (y > 12 && x < 20) {
        s.el.style.transform = "";
        at.current = null;
        return;
      }
      s.far = x > 64;
      s.el.style.transform = x > 12 ? `translateX(${Math.min(x - 12, 72)}px)` : "";
    },
    onTouchEnd: end,
    onTouchCancel() {
      if (at.current) at.current.far = false;
      end();
    },
  };
}
