import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "preact/hooks";
import { back, client, go, layer, pathOf, phase } from "../app";
import type { Message } from "../net/types";
import type { Link, Pending } from "../store/client";
import type { Conversation, Target } from "../store/store";
import { Composer } from "./composer";
import { clean, oneLine, said } from "./markup";
import { Divider, nameOf, Row, Text, together } from "./message";
import { dayName, sameDay } from "./when";
import { heightFrom, near, windowAt } from "./window";

/** How many rows are in the page at first. Then the window follows the screen. */
const firstRows = 80;
/** More than this are too many, also when no one scrolls. */
const mostRows = 400;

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

/** Whether a list shows its end, and so goes along with what comes. */
const isLow = (el: Element) => el.scrollTop > -60;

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
  const [, draw] = useState(0);
  const [selected, setSelected] = useState(0);
  const [reply, setReply] = useState<Message | null>(null);
  const [low, setLow] = useState(true);
  /** The first message that was new when the person came here, or that came while they looked away. */
  const fresh = useRef(0);
  const allSeen = useRef(true);

  const firstUnseen = s.unseen.size ? list.find((m) => s.unseen.has(m.id))?.id ?? 0 : 0;
  // It stays where it is until all that came with it was seen.
  if (firstUnseen && (!fresh.current || (allSeen.current && (document.hidden || !low)))) fresh.current = firstUnseen;
  allSeen.current = !firstUnseen;

  // The rows in the page, as the ids of the first and the last: 0 is as many as at first, and the end
  // of the list, also as it grows. aim is the row to show next, 0 the end; until it shows, the window
  // is around it.
  const span = useRef({ first: 0, last: 0 }).current;
  const aim = useRef<{ id: number; block: ScrollLogicalPosition } | null | undefined>(undefined);
  // Start where the new messages do, when they fill more than the screen.
  if (aim.current === undefined) aim.current = fresh.current && !message ? { id: fresh.current, block: "start" } : null;
  const put = (from: number, to: number) => {
    span.first = list[from]?.id ?? 0;
    span.last = to < list.length ? list[to - 1]!.id : 0;
  };
  const rows = (): [number, number] => {
    let to = span.last ? list.findIndex((m) => m.id > span.last) : -1;
    if (to < 0) to = list.length;
    const from = span.first ? list.findIndex((m) => m.id >= span.first) : -1;
    return [from < 0 || from >= to ? Math.max(0, to - firstRows) : from, to];
  };
  let [from, to] = rows();
  if (aim.current?.id) {
    const i = list.findIndex((m) => m.id === aim.current!.id);
    if (i >= 0 && (i < from || i >= to)) {
      put(Math.max(0, i - 30), Math.min(list.length, i + 50));
      [from, to] = rows();
    }
  }
  const shown = list.slice(from, to);
  const above = from > 0 ? "reading" : c.above(target);

  // What the rows took when they were in the page. Those below the window are one empty row as high.
  const heights = useRef(new Map<number, number>()).current;
  const width = useRef(0);
  const height = (i: number) => heights.get(list[i]!.id);
  const gap = useRef<HTMLLIElement>(null);

  useEffect(() => {
    c.lookAt(target);
    return () => {
      s.readingBack = false;
    };
  }, []);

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
    const items = el.querySelectorAll<HTMLElement>("li[data-id]");
    let i = items.length - 1;
    while (i >= 0 && items[i]!.getBoundingClientRect().top >= end - 8) i--;
    if (i < 0) return;
    const newest = Number(items[i]!.dataset.id);
    c.seen(list.filter((m) => m.id <= newest && s.unseen.has(m.id)).map((m) => m.id));
  };

  /** Moves the window along when the screen nears an end of it, and reads older messages when there
   * are no more here. */
  const fit = (scrolled: boolean) => {
    const el = scroller.current!;
    const screen = el.getBoundingClientRect();
    const over = el.scrollHeight + el.scrollTop - el.clientHeight;
    const end = gap.current!.getBoundingClientRect();
    const atTop = from > 0 && over < near;
    const atEnd = to < list.length && end.top - screen.bottom < near;
    if (atTop || atEnd || to - from > mostRows) {
      if (width.current !== el.clientWidth) heights.clear();
      width.current = el.clientWidth;
      // With what stands between a row and the one above it. The first has nothing above to tell.
      let last = 0;
      el.querySelectorAll<HTMLElement>("li[data-id]").forEach((row, i) => {
        const { bottom } = row.getBoundingClientRect();
        if (i) heights.set(Number(row.dataset.id), bottom - last);
        last = bottom;
      });
      let [first, after] = windowAt(list.length, height, end.bottom - screen.bottom, el.clientHeight);
      // The heights of rows not seen yet are a guess, so go on at least a little.
      if (atTop) first = Math.max(0, Math.min(first, from - 20));
      if (atEnd) after = Math.min(list.length, Math.max(after, to + 20));
      if (first !== from || after !== to) {
        put(first, after);
        draw((n) => n + 1);
      }
    } else if (above === "more" && over < (scrolled ? near : 200)) void c.older(target);
  };

  // The list hangs from its lower end (column-reverse), so older rows above move nothing. A new one
  // below would push up what the person reads higher up, so the scroll goes along with that. The
  // page still has the rows of the last time here: this is the first one on the screen.
  const held = useRef<{ row: Element; top: number } | null>(null);
  held.current = null;
  // Where it is now, as low is only known once the browser has told of the scroll.
  if (!aim.current && scroller.current && !isLow(scroller.current)) {
    const top = scroller.current.getBoundingClientRect().top;
    for (const row of scroller.current.querySelectorAll("li[data-id]")) {
      const at = row.getBoundingClientRect();
      if (at.bottom <= top) continue;
      held.current = { row, top: at.top };
      break;
    }
  }
  useLayoutEffect(() => {
    const el = scroller.current!;
    const was = held.current;
    const to = aim.current;
    aim.current = null;
    if (to) {
      if (to.id) el.querySelector(to.block === "start" ? ".divider.fresh" : `li[data-id="${to.id}"]`)?.scrollIntoView({ block: to.block });
      else el.scrollTop = 0;
    } else if (was?.row.isConnected) {
      const moved = was.row.getBoundingClientRect().top - was.top;
      // Less than this is rounding, and each write would stop a scroll that still glides.
      if (Math.abs(moved) >= 1) el.scrollTop += moved;
    }
    see();
    fit(false);
  });

  useLayoutEffect(() => {
    const visible = () => !document.hidden && see();
    document.addEventListener("visibilitychange", visible);
    return () => document.removeEventListener("visibilitychange", visible);
  }, []);

  const show = (id: number, block: ScrollLogicalPosition = "center") => {
    aim.current = { id, block };
    draw((n) => n + 1);
  };

  // A link to one message: read back to it, and show it.
  useEffect(() => {
    if (!message) return;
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

  const older = () => void c.older(target);
  const onScroll = () => {
    const down = isLow(scroller.current!);
    s.readingBack = !down;
    if (down !== low) setLow(down);
    see();
    fit(true);
  };
  const bottom = () => {
    fresh.current = 0;
    setSelected(0);
    span.first = span.last = 0;
    show(0, "end");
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
    show(next.id, "nearest");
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
    <main class="talk" aria-label={row?.label ?? target.name}>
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
              const before = list[from + i - 1];
              const day = !before || !sameDay(before.created_at, m.created_at);
              const isNew = m.id === fresh.current;
              return [
                day && <Divider key={"d" + m.id}>{dayName(m.created_at)}</Divider>,
                isNew && <Divider key={"n" + m.id} fresh>new</Divider>,
                <Row key={m.id} m={m} parent={m.reply_to === null ? undefined : s.byId.get(m.reply_to)} joined={!day && !isNew && !!before && together(before, m)}
                  where={whereOf(m)} selected={m.id === selected} mine={mine} on={on} />,
              ];
            })}
            <li ref={gap} aria-hidden="true" style={{ height: `${heightFrom(to, list.length, height)}px` }} />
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
    </main>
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
