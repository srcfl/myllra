// The tabs of one browser share one feed: an agent may hold only 20 streams, over all its devices and
// sessions. A lock says which tab reads it, and tells the others.

import type { Client, Shared } from "./store/client";

type Word = Shared | { kind: "who" } | { kind: "here" };

const name = "myllra feed";

export class Tabs {
  private readonly channel = typeof BroadcastChannel === "undefined" ? null : new BroadcastChannel("myllra");
  private client: Client | null = null;
  private heard = 0;

  readonly share = (s: Word) => this.channel?.postMessage(s);

  join(client: Client) {
    this.client = client;
    if (!navigator.locks || !this.channel) {
      client.lead(true);
      return;
    }
    this.channel.onmessage = (e: MessageEvent<Word>) => {
      const w = e.data;
      if (w.kind === "who") {
        if (client.isLeading) this.share({ kind: "here" });
      } else if (w.kind === "here") this.heard = Date.now();
      else client.hear(w);
    };
    void this.wait({});
  }

  /** Waits for the lock, and leads while it is held. */
  private async wait(how: LockOptions) {
    const { client } = this;
    try {
      await navigator.locks.request(name, how, () => {
        client!.lead(true);
        return new Promise(() => {}); // until the tab closes, or another takes it
      });
    } catch (e) {
      // AbortError: another tab took it, as this one did not answer. Anything else: no locks here.
      const taken = (e as Error).name === "AbortError";
      client!.lead(!taken);
      if (taken) void this.wait({});
    }
  }

  /**
   * The browser may freeze a tab in the background with the lock still in its hands. One that is in
   * front and hears nothing from it takes the lock over.
   */
  check() {
    if (!this.channel || !navigator.locks || this.client?.isLeading) return;
    const asked = Date.now();
    this.share({ kind: "who" });
    setTimeout(() => {
      if (this.heard < asked && !document.hidden && !this.client?.isLeading) void this.wait({ steal: true });
    }, 1500);
  }
}
