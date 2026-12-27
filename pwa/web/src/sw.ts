/// <reference lib="webworker" />
// The service worker: it starts the app without a network, and shows notifications. It keeps the app's
// own files and nothing else. What Myllra says is never kept here: the app keeps messages itself
// (store/db.ts), so there is one copy with one set of rules.

declare const self: ServiceWorkerGlobalScope;

// scripts/finish.mjs puts the built files here, and a hash of them all.
const files: string[] = JSON.parse('["__FILES__"]');
const cacheName = "app __VERSION__";
/** The views, which are all one page. */
const page = "/index.html";

self.addEventListener("install", (e) => {
  e.waitUntil(
    (async () => {
      const cache = await caches.open(cacheName);
      const before = (await caches.keys()).filter((k) => k !== cacheName);
      await Promise.all(files.map(async (f) => {
        // A name in assets/ holds a hash of what is in the file, so an old copy is as good.
        for (const k of f.startsWith("/assets/") ? before : []) {
          const had = await (await caches.open(k)).match(f);
          if (had) return cache.put(f, had);
        }
        const r = await fetch(f, { cache: "no-cache" });
        if (!r.ok) throw new Error(f);
        await cache.put(f, r);
      }));
    })(),
  );
});

self.addEventListener("activate", (e) => {
  e.waitUntil(
    (async () => {
      for (const k of await caches.keys()) if (k !== cacheName) await caches.delete(k);
      await self.clients.claim();
    })(),
  );
});

self.addEventListener("message", (e) => {
  if (e.data === "take over") void self.skipWaiting();
});

self.addEventListener("fetch", (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== "GET" || url.origin !== self.location.origin) return;
  const path = e.request.mode === "navigate" ? (/^\/(auth|api|push)\/|^\/healthz$|\.[a-z0-9]+$/.test(url.pathname) ? "" : page) : url.pathname;
  if (!files.includes(path)) return;
  e.respondWith(caches.open(cacheName).then(async (c) => (await c.match(path)) ?? fetch(e.request)));
});

interface Note {
  title: string;
  body?: string;
  navigate?: string;
  tag?: string;
}

self.addEventListener("push", (e) => {
  // Every push must show something: a browser takes the subscription away from an app that stays
  // silent. What is worth a note was decided before it was sent.
  let note: Note = { title: "Myllra", body: "There is something new." };
  try {
    note = { ...note, ...(e.data!.json() as { notification: Note }).notification };
  } catch {}
  e.waitUntil(
    Promise.all([
      self.registration.showNotification(note.title, { body: note.body, tag: note.tag, icon: "/icon-192.png", badge: "/badge.png", data: note.navigate }),
      (self.navigator as { setAppBadge?: () => Promise<void> }).setAppBadge?.().catch(() => {}),
    ]),
  );
});

self.addEventListener("notificationclick", (e) => {
  e.notification.close();
  const url = new URL(typeof e.notification.data === "string" ? e.notification.data : "/", self.location.origin);
  const path = url.origin === self.location.origin ? url.pathname : "/";
  e.waitUntil(
    (async () => {
      const [open] = await self.clients.matchAll({ type: "window" });
      if (!open) return self.clients.openWindow(path);
      await open.focus();
      open.postMessage({ go: path });
    })(),
  );
});

export {};
