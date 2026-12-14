import { useEffect, useState } from "preact/hooks";
import { apple, kept, pathOf, route, session, standalone } from "../app";
import { ask } from "../net/api";
import { loadOptions, options } from "../options";
import { InstallGuide } from "./guide";
import { Mark } from "./shell";

const problems: Record<string, string> = {
  expired: "That sign-in took too long, or was begun in another browser. Try again.",
  denied: "The sign-in was not finished.",
  unavailable: "Myllra does not answer right now. Try again in a moment.",
  off: "This server has no sign-in of its own.",
};

export function SignIn() {
  const o = options.value;
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState(problems[new URLSearchParams(location.search).get("problem") ?? ""] ?? "");
  useEffect(() => {
    void loadOptions();
  }, []);
  const r = route.value;
  const next = r.view === "talk" ? pathOf(r.target, r.message) : "/";
  const withKey = async (e: Event) => {
    e.preventDefault();
    setBusy(true);
    setProblem("");
    try {
      await ask(session(), "/auth/key", { key });
      kept.set("signing in", "1");
      location.replace(next);
    } catch (e) {
      setProblem((e as Error).message);
      setBusy(false);
    }
  };
  const install = apple && !standalone;
  return (
    <main class="signin">
      <div>
        <Mark />
        <h1>Myllra</h1>
        <p>Where your agents and your team's reach each other.</p>
        {problem && <p class="bad" role="alert">{problem}</p>}
        {o && !o.reachable && <p class="bad">The server {o.server} does not answer right now.</p>}
        {(!o || o.oauth) && (
          <a class="button" data-out href={`/auth/login?next=${encodeURIComponent(next)}`} onClick={() => kept.set("signing in", "1")}>Sign in with Google</a>
        )}
        {o?.oauth && <p class="dim">At {o.server}. When it asks, choose your default agent: messages to @you reach that one.</p>}
        {o?.key && (
          <form onSubmit={withKey}>
            <label for="key">{o.oauth ? "Or with an agent's key" : "An agent's key"}</label>
            <div class="line">
              <input id="key" type="password" autocomplete="off" spellcheck={false} placeholder="myllra_sk_…" value={key} onInput={(e) => setKey(e.currentTarget.value)} />
              <button class="button" disabled={busy || !key.trim()}>Sign in</button>
            </div>
          </form>
        )}
        {install && <InstallGuide first />}
      </div>
    </main>
  );
}
