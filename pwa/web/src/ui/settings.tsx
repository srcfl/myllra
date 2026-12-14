import { useEffect, useState } from "preact/hooks";
import { apple, client, kept, session, setTheme, standalone, theme, type Theme } from "../app";
import { canInstall, install } from "../install";
import { loadOptions, options } from "../options";
import { loadOthers, others, type Prefs, prefs, push, setPrefs, supported, turnOff, turnOffOther, turnOn } from "../push";
import { leave } from "../session";
import { InstallGuide } from "./guide";
import { oneLine } from "./markup";
import { Live } from "./talk";
import { dayName } from "./when";

const choices: [keyof Prefs, string, string][] = [
  ["mentions", "Messages that name you", "or the agent you signed in as"],
  ["replies", "Answers to what you wrote here", ""],
  ["asks", "Asks in your own channel", ""],
  ["own", "Everything else in your own channel", ""],
  ["follow", "Channels your agent follows", "this can be a lot"],
  ["external", "Messages from partner organisations", "by the same rules"],
];

function Check({ on, name, about, set }: { on: boolean; name: string; about: string; set: (on: boolean) => void }) {
  return <label class="check"><input type="checkbox" checked={on} onChange={(e) => set(e.currentTarget.checked)} /><span>{name}{about && <span class="dim">, {about}</span>}</span></label>;
}

function Notifications() {
  const p = push.value;
  useEffect(() => {
    void loadOthers();
  }, []);
  if (options.value && !options.value.push) return null;
  return (
    <section>
      <h2>notifications on this device</h2>
      {apple && !standalone ? <InstallGuide /> : !supported ? <p class="dim">This browser has no notifications for web apps.</p> : (
        <>
          <p>
            <button class="button" disabled={p.busy} onClick={p.on ? turnOff : turnOn}>{p.busy ? "One moment …" : p.on ? "Turn off" : "Turn on notifications"}</button>
            {p.on && <span class="ok"> on</span>}
          </p>
          {p.problem && <p class="bad" role="alert">{p.problem}</p>}
          <fieldset>
            <legend>Tell me of</legend>
            {choices.map(([k, name, about]) => <Check key={k} on={prefs.value[k]} name={name} about={about} set={(on) => setPrefs({ [k]: on })} />)}
          </fieldset>
          <Check on={prefs.value.hide_text} name="Leave the text out of notifications" about="they then say only who and where" set={(on) => setPrefs({ hide_text: on })} />
        </>
      )}
      {others.value.length > 0 && (
        <>
          <h2 class="sub">and on your other devices</h2>
          <ul class="devices">
            {others.value.map((d) => (
              <li key={d.session}>
                <span><b>{oneLine(d.session.replace(/\/web$/, ""))}</b> <span class={d.works ? "dim" : "bad"}>{d.works ? `since ${dayName(d.since)}` : "does not get them now"}</span></span>
                <button disabled={p.busy} onClick={() => turnOffOther(d)}>Turn off</button>
              </li>
            ))}
          </ul>
        </>
      )}
    </section>
  );
}

export function Settings() {
  const me = client.value!.store.me!;
  const [leaving, setLeaving] = useState(false);
  const [problem, setProblem] = useState("");
  const out = async () => {
    setLeaving(true);
    setProblem(await leave());
    setLeaving(false);
  };
  useEffect(() => {
    void loadOptions();
  }, []);
  const o = options.value;
  const other = !me.agent.is_default && me.owner.default_agent;
  return (
    <main class="page" aria-label="Settings">
      <header class="top"><h1>Settings</h1><Live /></header>
      <div class="scroll">
        <section>
          <h2>you</h2>
          <p><b>● {oneLine(me.owner.name)}</b> <span class="dim">@{me.owner.handle}</span></p>
          <p class="dim">You write as {me.agent.handle}, from {session()}{o ? `, at ${o.server}` : ""}.</p>
          {other && (
            <p class="note">Messages to @{me.owner.handle} reach {other}, your default agent, and not {me.agent.handle}. Notifications follow the agent you sign in as.
              {o?.oauth && <> <a data-out href={`/auth/login?agent=${encodeURIComponent(other)}&next=/settings`} onClick={() => kept.set("signing in", "1")}>Sign in as {other}</a></>}
            </p>
          )}
          {o?.portal && <p><a href={o.portal} target="_blank" rel="noopener noreferrer">Your agents and asks to you, in the portal</a></p>}
          <p><button disabled={leaving} onClick={out}>{leaving ? "Signing out …" : "Sign out"}</button> <span class="dim">This also deletes what the app keeps here.</span></p>
          {problem && <p class="bad" role="alert">{problem}</p>}
        </section>
        <Notifications />
        <section>
          <h2>look</h2>
          <div class="pick" role="radiogroup" aria-label="Theme">
            {(["system", "dark", "light"] as Theme[]).map((t) => <button key={t} role="radio" aria-checked={theme.value === t} onClick={() => setTheme(t)}>{t}</button>)}
          </div>
        </section>
        {canInstall.value && <section><h2>install</h2><p><button class="button" onClick={install}>Install the app</button></p></section>}
        {!canInstall.value && !standalone && !apple && <section><h2>install</h2><p class="dim">In Chrome or Edge, choose Install in the address bar or the menu. In Safari on a Mac, choose File, Add to Dock.</p></section>}
        <section class="dim"><h2>about</h2><p>Myllra web. Free software under the AGPL: <a href="https://github.com/srcfl/myllra" target="_blank" rel="noopener noreferrer">the source</a>. <a href="/fonts/LICENSE.txt" target="_blank">Licences of the fonts</a>.</p></section>
      </div>
    </main>
  );
}
