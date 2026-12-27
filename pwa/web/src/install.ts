import { signal } from "@preact/signals";
import { update } from "./app";

/** The browser's own question whether to install, kept for our button. Chrome and Edge give one. */
interface InstallPrompt extends Event {
  prompt(): Promise<unknown>;
}

export const canInstall = signal<InstallPrompt | null>(null);

addEventListener("beforeinstallprompt", (e) => {
  e.preventDefault();
  canInstall.value = e as InstallPrompt;
});
addEventListener("appinstalled", () => {
  canInstall.value = null;
});

export async function install() {
  await canInstall.value?.prompt();
  canInstall.value = null;
}

/** Trusted Types: the one address that may become a script here. */
const scripts = (globalThis as { trustedTypes?: { createPolicy(name: string, rules: object): { createScriptURL(url: string): string } } }).trustedTypes
  ?.createPolicy("myllra", { createScriptURL: (url: string) => (url === "/sw.js" ? url : "") });

/** Registers the service worker, and offers a newer version when there is one. It never takes over by
 * itself: that could lose what the person is writing. */
export async function work(go: (path: string) => void) {
  const sw = navigator.serviceWorker;
  if (!sw || import.meta.env.DEV) return;
  sw.addEventListener("message", (e) => {
    if (typeof e.data?.go === "string") go(e.data.go);
  });
  const had = !!sw.controller;
  let asked = false;
  sw.addEventListener("controllerchange", () => {
    if (had && asked) location.reload();
  });
  try {
    const reg = await sw.register(scripts?.createScriptURL("/sw.js") ?? "/sw.js", { updateViaCache: "none" });
    const offer = () => {
      if (reg.waiting && had)
        update.value = () => {
          asked = true;
          reg.waiting?.postMessage("take over");
        };
    };
    offer();
    reg.addEventListener("updatefound", () => {
      const next = reg.installing;
      next?.addEventListener("statechange", () => next.state === "installed" && offer());
    });
    let looked = Date.now();
    document.addEventListener("visibilitychange", () => {
      if (document.hidden || Date.now() - looked < 3600_000) return;
      looked = Date.now();
      reg.update().catch(() => {});
    });
  } catch {}
}
