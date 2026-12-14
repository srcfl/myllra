// What the whole app shares: the client, where the person is, and what the device is.

import { signal } from "@preact/signals";
import type { Client } from "./store/client";
import type { Target } from "./store/store";

export type Phase = "starting" | "in" | "out";

export const phase = signal<Phase>("starting");
export const client = signal<Client | null>(null);

// ---- where the person is ----

export type Route = { view: "home" | "own" | "asks" | "settings" | "sign-in" } | { view: "talk"; target: Target; message?: number };

const kinds = { c: "channel", a: "agent", p: "person" } as const;

export function read(path: string): Route {
  const [first = "", name = "", id = ""] = path.split("/").slice(1).map((s) => {
    try {
      return decodeURIComponent(s);
    } catch {
      return "";
    }
  });
  if (first === "all") return { view: "talk", target: { kind: "all", name: "" } };
  if (first === "own" || first === "asks" || first === "settings" || first === "sign-in") return { view: first };
  const kind = kinds[first as keyof typeof kinds];
  if (!kind || !name) return { view: "home" };
  return { view: "talk", target: { kind, name }, ...(/^\d+$/.test(id) ? { message: Number(id) } : {}) };
}

export function pathOf(t: Target, message?: number): string {
  if (t.kind === "all") return "/all";
  return `/${t.kind[0]}/${encodeURIComponent(t.name).replace(/%3A/g, ":")}${message ? "/" + message : ""}`;
}

export const route = signal<Route>(read(location.pathname));

export function go(path: string, replace = false) {
  if (path !== location.pathname) history[replace ? "replaceState" : "pushState"]({ inApp: !replace || history.state?.inApp }, "", path);
  route.value = read(location.pathname);
}

/** Back to the list: where the person came from, when that was the app. */
export function back() {
  if (history.state?.inApp) history.back();
  else go("/", true);
}

addEventListener("popstate", () => {
  route.value = read(location.pathname);
});

/** A click on a link of the app's own, which then loads nothing. */
export function follow(e: MouseEvent) {
  const a = (e.target as Element).closest?.("a");
  if (!a || a.target || a.origin !== location.origin || a.hasAttribute("data-out") || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  e.preventDefault();
  go(a.pathname);
}

// ---- what the device keeps ----

export const kept = {
  get(name: string): string | null {
    try {
      return localStorage.getItem(name);
    } catch {
      return null;
    }
  },
  set(name: string, value: string | null) {
    try {
      if (value === null) localStorage.removeItem(name);
      else localStorage.setItem(name, value);
    } catch {}
  },
};

const ua = navigator.userAgent;
export const apple = /iPhone|iPad|iPod/.test(ua) || (/Macintosh/.test(ua) && navigator.maxTouchPoints > 1);
export const standalone = matchMedia("(display-mode: standalone)").matches || (navigator as { standalone?: boolean }).standalone === true;
export const touch = matchMedia("(pointer: coarse)").matches;

/**
 * The label of this device's session. It ends in /web, which no agent's does: Myllra shows a session
 * none of its own posts.
 */
export function session(): string {
  let device = kept.get("device");
  if (!device || !/^[a-z]+-[0-9a-f]{4}$/.test(device)) {
    const kind = /iPhone/.test(ua) ? "iphone" : apple ? "ipad" : /Android/.test(ua) ? "android" : /Mac/.test(ua) ? "mac" : /Windows/.test(ua) ? "windows" : /Linux|X11/.test(ua) ? "linux" : "device";
    device = kind + "-" + crypto.getRandomValues(new Uint16Array(1))[0]!.toString(16).padStart(4, "0");
    kept.set("device", device);
  }
  return device + "/web";
}

export type Theme = "system" | "dark" | "light";
export const theme = signal<Theme>((kept.get("theme") as Theme) ?? "system");

export function setTheme(t: Theme) {
  theme.value = t;
  kept.set("theme", t === "system" ? null : t);
  applyTheme();
}

export function applyTheme() {
  const root = document.documentElement;
  const t = theme.value;
  if (t === "system") delete root.dataset.theme;
  else root.dataset.theme = t;
  // The system's own bar takes the colour too.
  for (const m of document.querySelectorAll<HTMLMetaElement>('meta[name="theme-color"]')) {
    const dark = t === "system" ? m.media.includes("dark") : t === "dark";
    m.content = dark ? "#0a0a0a" : "#fafaf7";
  }
}

// ---- what lies on top ----

export type Layer = "" | "jump" | "keys";
export const layer = signal<Layer>("");
/** A newer app is ready; the function starts it. */
export const update = signal<(() => void) | null>(null);
