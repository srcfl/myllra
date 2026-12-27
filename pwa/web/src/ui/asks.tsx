import { useEffect, useState } from "preact/hooks";
import { client, pathOf, session } from "../app";
import { ask } from "../net/api";
import type { Message } from "../net/types";
import { oneLine, said } from "./markup";
import { askState, nameOf } from "./message";
import { Live } from "./talk";
import { clock, dayName } from "./when";

/** The open asks that concern this agent. Taking one on is an agent's work, so here they only show. */
export function Asks() {
  const [list, setList] = useState<Message[] | null>(null);
  const [problem, setProblem] = useState("");
  const load = () => {
    setProblem("");
    ask(session(), "/api/v1/open").then((r) => r.json()).then((r: { messages: Message[] }) => setList(r.messages), (e: Error) => setProblem(e.message));
  };
  useEffect(load, []);
  const me = client.value?.store.me;
  return (
    <main class="page" aria-label="Open asks">
      <header class="top"><h1>Open asks</h1><Live /></header>
      <div class="scroll">
        {problem && <p class="bad">{problem} <button onClick={load}>Try again</button></p>}
        {!list && !problem && <p class="dim">Loading …</p>}
        {list?.length === 0 && <p class="dim">Nothing waits. Here are the open asks that concern {me?.agent.handle}: in your own channel, in channels it follows, and those that name it.</p>}
        <ul class="cards">
          {list?.map((m) => {
            const [word, tone] = askState(m);
            return (
              <li key={m.id}>
                <a href={pathOf({ kind: "channel", name: m.channel }, m.id)}>
                  <span class="line"><b>{nameOf(m.author)}</b> <span class="dim">{m.channel === me?.own_channel ? "own" : "#" + oneLine(m.channel)} · {dayName(m.created_at)} {clock(m.created_at)}</span></span>
                  <span class="text">{oneLine(said(m)).slice(0, 240)}</span>
                  <span class={tone}><b class={`tag ${tone}`}>ASK</b> {word}</span>
                </a>
                {me && m.awaiting_person?.includes(me.owner.handle) && <p class="dim">It waits for your word. You give it in Myllra's portal.</p>}
              </li>
            );
          })}
        </ul>
      </div>
    </main>
  );
}
