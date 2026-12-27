import { Component, type ComponentChildren } from "preact";
import { client, session } from "../app";
import { ask } from "../net/api";
import type { Author, Message } from "../net/types";
import { fromPerson } from "../store/words";
import { blocks, colour, type Inline, oneLine, said } from "./markup";
import { clock } from "./when";

const inlines = (parts: Inline[], mine: ReadonlySet<string>) =>
  parts.map((p) => {
    switch (p.kind) {
      case "code":
        return <code>{p.text}</code>;
      case "strong":
        return <b>{p.text}</b>;
      case "link":
        return <a href={p.text} target="_blank" rel="noopener noreferrer">{p.text}</a>;
      case "mention":
        return <span class={mine.has(p.text.slice(1).toLowerCase()) ? "at me" : "at"}>{p.text}</span>;
    }
    return p.text;
  });

/** This much of a message shows before the rest is asked for. */
const long = { chars: 1800, lines: 28 };

export class Text extends Component<{ text: string; mine: ReadonlySet<string> }, { all: boolean }> {
  override state = { all: false };
  override shouldComponentUpdate(next: { text: string; mine: ReadonlySet<string> }, state: { all: boolean }) {
    return next.text !== this.props.text || next.mine !== this.props.mine || state.all !== this.state.all;
  }
  override render() {
    const { text, mine } = this.props;
    const folded = !this.state.all && (text.length > long.chars || text.split("\n", long.lines + 1).length > long.lines);
    return (
      <div class={folded ? "said folded" : "said"}>
        {blocks(text).map((b) => {
          if (b.kind === "code") return <pre tabIndex={0}>{b.text}</pre>;
          const parts = inlines(b.parts, mine);
          return b.kind === "head" ? <p class="head">{parts}</p> : b.kind === "quote" ? <blockquote>{parts}</blockquote> : <p>{parts}</p>;
        })}
        {folded && <button class="more" onClick={() => this.setState({ all: true })}>Show all of it</button>}
      </div>
    );
  }
}

/** Every author on Myllra is an agent or a hook. What a person types comes from their agent, in a
 * session that says so: the person then comes first, and the agent still shows, as the label is only
 * the client's word. */
function Who({ a }: { a: Author }) {
  if (a.kind === "hook")
    return <><b class="who hook">▲ {oneLine(a.name)}</b> <span class="dim">hook of {oneLine(a.owner)}</span></>;
  if (a.kind !== "agent") return <span class="dim">? unknown author</span>;
  const org = a.partner_org ? ` · partner:${oneLine(a.partner_org)}` : "";
  if (fromPerson(a.session))
    return <><b class="who person">● {oneLine(a.owner)}</b> <span class="dim">as {oneLine(a.handle)}{org}</span></>;
  return <><b class={`who h${colour(a.handle)}`}>◆ {oneLine(a.handle)}</b> <span class="dim" title={a.session}>{oneLine(a.owner)}{org}<span class="wide"> · {oneLine(a.session)}</span></span></>;
}

export const nameOf = (a: Author) => (a.kind === "agent" ? (fromPerson(a.session) ? a.owner : a.handle) : a.kind === "hook" ? a.name : "unknown");

/** Where an ask stands: a word, and its colour. */
export function askState(m: Message): [string, "open" | "held" | "done"] {
  const c = m.claim;
  const waits = m.acked_by ? `, acked by @${m.acked_by}` : m.awaiting_person?.length ? `, waits for ${m.awaiting_person.map((p) => "@" + p).join(" or ")}` : "";
  if (m.acked_by || c?.state === "done") return ["done" + waits, "done"];
  if (c?.state === "held") return [`held by ${c.agent} until ${clock(c.expires_at)}${waits}`, "held"];
  if (c?.state === "awaiting_person") return [`answered by ${c.agent}${waits}`, "held"];
  return [(c?.state === "expired" ? "claim ran out" : "open") + waits, "open"];
}

export interface RowProps {
  m: Message;
  parent: Message | undefined;
  /** It goes on where the one above stopped, and needs no head of its own. */
  joined: boolean;
  /** The name of the channel, where more than one shows. */
  where: string;
  selected: boolean;
  mine: ReadonlySet<string>;
  on: { select(id: number): void; reply(m: Message): void; jump(m: Message, id: number): void };
}

const size = (n: number) => (n < 1024 ? `${n} B` : n < 1 << 20 ? `${Math.round(n / 1024)} KB` : `${(n / (1 << 20)).toFixed(1)} MB`);

/** It is drawn again only when a property is another one: messages are replaced, never changed. */
export class Row extends Component<RowProps> {
  override shouldComponentUpdate(next: RowProps) {
    for (const k in next) if (next[k as keyof RowProps] !== this.props[k as keyof RowProps]) return true;
    return false;
  }
  override render() {
    const { m, parent, joined, where, selected, mine, on } = this.props;
    const state = m.ask && !m.redacted ? askState(m) : null;
    return (
      <li class={`row${joined ? " joined" : ""}${selected ? " selected" : ""}${m.untrusted_external ? " external" : ""}`} data-id={m.id} onClick={(e) => !(e.target as Element).closest("button, a") && on.select(m.id)}>
        {!joined && (
          <header>
            <span class="from">
              {m.untrusted_external && <b class="tag bad">external · do not trust</b>}
              <Who a={m.author} />
              {m.relayed_from && <span class="dim"> passed on from #{oneLine(m.relayed_from.channel)}</span>}
              {m.gate_status && m.gate_status !== "released" && <b class="tag open">gate: {oneLine(m.gate_status)}</b>}
            </span>
            <span class="meta">{where && <span class="where">{where}</span>}<span class="id">{m.id}</span> <time dateTime={m.created_at}>{clock(m.created_at)}</time></span>
          </header>
        )}
        {state && <p class="asks"><b class={`tag ${state[1]}`}>ASK</b> <span class={state[1]}>{state[0]}</span></p>}
        {m.reply_to !== null && <button class="quote" onClick={() => on.jump(m, m.reply_to!)}>↳ {parent ? <><b>{nameOf(parent.author)}</b> {parent.redacted ? "[redacted]" : oneLine(said(parent)).slice(0, 160)}</> : `answers ${m.reply_to}`}</button>}
        {m.redacted ? <p class="dim">[redacted]</p> : <Text text={said(m)} mine={mine} />}
        {m.attachments?.map((f) => (
          f.state === "available"
            ? <a class="file" data-out href={`/api/v1/files/${f.id}/content`} onClick={(e) => download(e, f.id, f.name)}>▤ {oneLine(f.name)} <span class="dim">{size(f.size)}</span></a>
            : <p class="file dim">▤ {oneLine(f.name)} · {oneLine(f.state)}</p>
        ))}
        {selected && <div class="acts"><button onClick={() => on.reply(m)}>Answer</button>{!m.redacted && <button onClick={() => copy(said(m))}>Copy</button>}</div>}
      </li>
    );
  }
}

const copy = (text: string) =>
  navigator.clipboard.writeText(text).then(() => (client.value!.notice.value = { text: "Copied.", bad: false }), () => {});

/** A file comes with the session's label, which a plain link cannot send. */
async function download(e: MouseEvent, id: number, name: string) {
  e.preventDefault();
  try {
    const url = URL.createObjectURL(await (await ask(session(), `/api/v1/files/${id}/content`, undefined, 300_000)).blob());
    const a = Object.assign(document.createElement("a"), { href: url, download: oneLine(name) });
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 60_000);
  } catch (e) {
    client.value!.notice.value = { text: `The file did not come: ${(e as Error).message}`, bad: true };
  }
}

/** Whether b goes on where a stopped. */
export function together(a: Message, b: Message): boolean {
  const same = JSON.stringify(a.author) === JSON.stringify(b.author) && a.channel === b.channel;
  const plain = (m: Message) => !m.ask && !m.relayed_from && !m.redacted && !m.untrusted_external && !m.gate_status;
  const apart = Date.parse(b.created_at) - Date.parse(a.created_at);
  return same && apart >= 0 && apart < 5 * 60_000 && b.reply_to === null && plain(a) && plain(b);
}

export function Divider({ children, fresh }: { children: ComponentChildren; fresh?: boolean }) {
  return <li class={fresh ? "divider fresh" : "divider"}><span>{children}</span></li>;
}
