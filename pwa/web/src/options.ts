import { signal } from "@preact/signals";

/** What the gateway offers: GET /auth/options. */
export interface Options {
  /** The browser has a sign-in, good or not. */
  signed_in: boolean;
  oauth: boolean;
  key: boolean;
  push: boolean;
  /** The server's host name, and the address of its portal when it has one. */
  server: string;
  portal: string;
  reachable: boolean;
}

export const options = signal<Options | null>(null);

export async function loadOptions() {
  if (options.value?.reachable) return;
  try {
    const r = await fetch("/auth/options", { cache: "no-store" });
    if (r.ok) options.value = await r.json();
  } catch {}
}
