// Measures the app against a server on this machine: `npm run measure`. The numbers in README.md come
// from here. Lighthouse runs when LIGHTHOUSE names its command, such as "npx lighthouse@13.8.0".
import { execFile } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { promisify } from "node:util";
import { chromium } from "@playwright/test";

const { APP_URL: app, APP_KEY: key, CONTROL_URL: control, LIGHTHOUSE: lighthouse, CHROMIUM } = process.env;
const port = 9333;
const dir = mkdtempSync(join(tmpdir(), "myllra-measure-"));
const context = await chromium.launchPersistentContext(join(dir, "profile"), {
  ...(CHROMIUM ? { executablePath: CHROMIUM } : { channel: "chromium" }),
  args: [`--remote-debugging-port=${port}`], viewport: { width: 412, height: 823 }, hasTouch: true, isMobile: true,
});

async function audit(name, url, ...more) {
  if (!lighthouse) return;
  const out = join(dir, "report.json");
  const [cmd, ...args] = lighthouse.split(" ");
  // Not the kind that waits: Playwright must go on answering the browser, or a new tab stays paused.
  await promisify(execFile)(cmd, [...args, url, `--port=${port}`, "--output=json", `--output-path=${out}`, "--quiet", "--only-categories=performance,accessibility,best-practices", ...more], { timeout: 180_000 });
  const r = JSON.parse(readFileSync(out, "utf8"));
  const score = Object.values(r.categories).map((c) => `${c.title} ${Math.round(c.score * 100)}`).join(", ");
  const value = (id) => r.audits[id]?.displayValue;
  console.log(`${name}\n  ${score}\n  first paint ${value("first-contentful-paint")}, largest ${value("largest-contentful-paint")}, blocked ${value("total-blocking-time")}, shift ${value("cumulative-layout-shift")}, sent ${value("total-byte-weight")}`);
  for (const a of Object.values(r.audits)) {
    const counts = r.categories.accessibility.auditRefs.concat(r.categories["best-practices"].auditRefs, r.categories.performance.auditRefs).some((x) => x.id === a.id && x.weight);
    if (counts && a.score !== null && a.score < 0.9) console.log(`  - ${a.id}: ${a.title} ${a.displayValue ?? ""} ${(a.details?.items ?? []).slice(0, 3).map((i) => i.node?.snippet ?? i.description ?? i.source ?? "").join(" | ").slice(0, 400)}`);
  }
}

const median = (list) => list.sort((a, b) => a - b)[Math.floor(list.length / 2)];
const ms = (n) => `${Math.round(n)} ms`;

try {
  await audit("Lighthouse, first visit, a phone on slow 4G: the sign-in", app + "/");
  await audit("Lighthouse, first visit, a desktop: the sign-in", app + "/", "--preset=desktop");

  const page = context.pages()[0] ?? (await context.newPage());
  await page.goto(app + "/");
  await page.getByLabel(/agent's key/).fill(key);
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.getByRole("status").filter({ hasText: "live" }).first().waitFor();
  await page.goto(app + "/c/general");
  await page.locator("li[data-id]").first().waitFor();
  await page.evaluate(() => navigator.serviceWorker.ready);
  await page.waitForTimeout(3000);

  await audit("Lighthouse, signed in, a phone on slow 4G: a conversation", app + "/c/general", "--disable-storage-reset");
  await audit("Lighthouse, signed in, a desktop: a conversation", app + "/c/general", "--disable-storage-reset", "--preset=desktop");

  const cdp = await context.newCDPSession(page);
  // When the first message is on the screen, counted from the start of the navigation.
  const start = async () => {
    await page.goto(app + "/c/general", { waitUntil: "commit" });
    return page.evaluate(() => new Promise((done) => {
      const look = () => (document.querySelector("li[data-id]") ? requestAnimationFrame(() => setTimeout(() => done(performance.now()), 0)) : requestAnimationFrame(look));
      look();
    }));
  };
  const starts = async (n = 9) => {
    const list = [];
    for (let i = 0; i < n; i++) list.push(await start());
    return ms(median(list));
  };
  console.log(`\nFrom a tap on the icon to messages on the screen, with the app installed (median of 9)`);
  console.log(`  this machine                        ${await starts()}`);
  await cdp.send("Emulation.setCPUThrottlingRate", { rate: 4 });
  console.log(`  a processor four times slower       ${await starts()}`);
  await cdp.send("Network.enable");
  await cdp.send("Network.emulateNetworkConditions", { offline: true, latency: 0, downloadThroughput: 0, uploadThroughput: 0 });
  console.log(`  and without a network               ${await starts()}`);
  await cdp.send("Network.emulateNetworkConditions", { offline: false, latency: 0, downloadThroughput: -1, uploadThroughput: -1 });
  await cdp.send("Emulation.setCPUThrottlingRate", { rate: 1 });

  await page.goto(app + "/c/general");
  await page.getByRole("status").filter({ hasText: "live" }).first().waitFor();
  const live = [];
  for (let i = 0; i < 15; i++) {
    const text = `measure ${i} ${Math.random()}`;
    const seen = page.evaluate((text) => new Promise((done) => {
      const look = () => (document.querySelector("ol")?.textContent?.includes(text) ? done(Date.now()) : requestAnimationFrame(look));
      look();
    }), text);
    const sent = Date.now();
    await fetch(control + "/say", { method: "POST", body: JSON.stringify({ agent: "bob-desk", channel: "general", text }) });
    live.push((await seen) - sent);
  }
  console.log(`\nFrom another agent's post to the message on the screen (median of 15): ${ms(median(live))}`);

  // Reading far back, in the view of all channels: first what must come from the server, then, from the
  // newest again, what is here already.
  const back = () => page.evaluate(async () => {
    const el = document.querySelector(".talk .scroll");
    const times = [];
    const ids = new Set();
    let last = performance.now();
    for (let still = 0, at = 1; still < 200; ) {
      el.scrollTop -= 400;
      still = el.scrollTop === at ? still + 1 : 0;
      at = el.scrollTop;
      await new Promise((r) => requestAnimationFrame(r));
      const now = performance.now();
      if (!still) times.push(now - last);
      for (const li of document.querySelectorAll("li[data-id]")) ids.add(li.dataset.id);
      last = performance.now();
    }
    times.sort((a, b) => a - b);
    return { rows: ids.size, middle: times[times.length >> 1], slow: times[Math.floor(times.length * 0.99)], worst: times.at(-1) };
  });
  await page.goto(app + "/all");
  await page.locator("li[data-id]").first().waitFor();
  await back();
  await page.evaluate(() => (document.querySelector(".talk .scroll").scrollTop = 0));
  await page.waitForTimeout(500);
  const f = await back();
  console.log(`Scrolling back through ${f.rows} messages that are loaded: a frame takes ${ms(f.middle)} in the middle, ${ms(f.slow)} at the 99th of 100, ${ms(f.worst)} at worst`);
  await cdp.send("Performance.enable");
  await cdp.send("HeapProfiler.collectGarbage");
  const { metrics } = await cdp.send("Performance.getMetrics");
  console.log(`Memory of the page's JavaScript then: ${(metrics.find((m) => m.name === "JSHeapUsedSize").value / 1048576).toFixed(1)} MB`);
} finally {
  await context.close();
  rmSync(dir, { recursive: true, force: true });
}
