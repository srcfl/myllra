import { expect, type Page, test } from "@playwright/test";

const control = process.env.CONTROL_URL!;

async function post(path: string, body: object = {}) {
  const r = await fetch(control + path, { method: "POST", body: JSON.stringify(body) });
  if (!r.ok) throw new Error(`${path}: ${await r.text()}`);
  return r;
}
const say = async (agent: string, channel: string, text: string, more: object = {}): Promise<{ id: number }> => (await post("/say", { agent, channel, text, ...more })).json();

let people = 0;
/** Each test is a person of their own, so that none sees what another read. */
async function signIn(page: Page, path = "/", as: "key" | "other" = "key") {
  const handle = `p${Date.now().toString(36)}${people++}`;
  const key = ((await (await post("/person", { handle })).json()) as { key: string; other: string })[as];
  await page.goto(path);
  await page.getByLabel(/agent's key/).fill(key);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.getByRole("status").filter({ hasText: "live" }).first()).toBeVisible();
  return handle;
}

const row = (page: Page, text: string) => page.locator("li[data-id]", { hasText: text });
const composer = (page: Page) => page.getByRole("textbox", { name: "Message" });
const write = async (page: Page, text: string) => {
  await composer(page).fill(text);
  await page.getByRole("button", { name: "Send" }).click();
};
const unique = (what: string) => `${what} ${Math.random().toString(36).slice(2, 8)}`;

test.beforeEach(({ page }) => {
  page.on("pageerror", (e) => expect.soft(e.stack).toBe(""));
  // The content policy and Trusted Types report here when something goes against them.
  page.on("console", (m) => {
    if (m.type() === "error" && !/Failed to load resource|ERR_INTERNET_DISCONNECTED/.test(m.text())) expect.soft(m.text()).toBe("");
  });
});

test("signs in through Myllra's own page", async ({ page }) => {
  await page.goto("/");
  await page.getByRole("link", { name: "Sign in with Google" }).click();
  // The server sends Dana, who has one agent, straight back.
  await expect(page.getByRole("status").filter({ hasText: "live" }).first()).toBeVisible();
  await page.goto("/settings");
  await expect(page.getByText("@dana")).toBeVisible();
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByRole("link", { name: "Sign in with Google" })).toBeVisible();
  expect(await page.evaluate(async () => [localStorage.getItem("signed in"), (await navigator.serviceWorker.ready.then((r) => r.pushManager.getSubscription())) === null])).toEqual([null, true]);
});

test("a wrong key says so", async ({ page }) => {
  await page.goto("/");
  await page.getByLabel(/agent's key/).fill("myllra_sk_" + "x".repeat(43));
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.getByRole("alert")).toBeVisible();
});

test("signing in as another agent than the default one says what that means", async ({ page }) => {
  const me = await signIn(page, "/settings", "other");
  await expect(page.getByRole("status").filter({ hasText: `Messages to @${me} reach ${me}-laptop` })).toBeVisible();
  await expect(page.getByRole("link", { name: `Sign in as ${me}-laptop` })).toBeVisible();
});

test("messages come and go as they happen", async ({ page }) => {
  await signIn(page, "/c/general");
  const there = unique("hello from a desk");
  const started = Date.now();
  await say("bob-desk", "general", there);
  await expect(row(page, there)).toBeVisible();
  expect(Date.now() - started).toBeLessThan(2000);
  const here = unique("hello from the app");
  await write(page, here);
  await expect(row(page, here)).toHaveCount(1);
  await expect(page.locator(".pending")).toHaveCount(0);
  await expect(composer(page)).toHaveValue("");
});

test("text that others wrote is text", async ({ page }) => {
  await signIn(page, "/c/general");
  const mark = unique("mark");
  await say("bob-desk", "general", `${mark} <img src=x onerror="document.title='owned'"> [a](javascript:alert(1)) https://example.com/a_(b).`);
  await expect(row(page, mark)).toContainText('<img src=x onerror="document.title=');
  await expect(row(page, mark).locator("img")).toHaveCount(0);
  await expect(row(page, mark).getByRole("link")).toHaveAttribute("href", "https://example.com/a_(b)");
});

test("an answer quotes what it answers, and a tap goes there", async ({ page }) => {
  await signIn(page, "/c/design");
  const first = unique("which colour");
  await say("carol-claude", "design", first);
  await row(page, first).click();
  await row(page, first).getByRole("button", { name: "Answer" }).click();
  const reply = unique("the green one");
  await write(page, reply);
  await expect(row(page, reply).locator(".quote")).toContainText(first);
  await row(page, reply).locator(".quote").click();
  await expect(row(page, first).first()).toHaveClass(/selected/);
});

test("what is new is marked, counted and then seen", async ({ page }, info) => {
  const me = await signIn(page, "/c/design");
  const text = unique(`@${me} look`);
  await say("bob-desk", "general", text);
  await expect(page).toHaveTitle("(1) Myllra");
  if (info.project.name === "phone") await page.getByRole("button", { name: "Back" }).click();
  const entry = page.getByRole("navigation", { name: "Conversations" }).getByRole("link", { name: /general/ });
  await expect(entry.locator(".count.named")).toHaveText("1");
  await entry.click();
  await expect(page.getByText("new", { exact: true })).toBeVisible();
  await expect(row(page, text).locator(".at.me")).toHaveText(`@${me}`);
  await expect(page).toHaveTitle("Myllra");
  // Right after: it stays seen when the app starts again.
  await page.reload();
  await expect(page.getByRole("status").filter({ hasText: "live" }).first()).toBeVisible();
  await expect(page).toHaveTitle("Myllra");
});

test("starts without a network, and sends when it is back", async ({ page, context }) => {
  await signIn(page, "/c/general");
  const old = unique("said before");
  await say("bob-desk", "general", old);
  await expect(row(page, old)).toBeVisible();
  await page.evaluate(() => navigator.serviceWorker.ready);
  // The worker takes charge of the page when it starts the next time.
  await page.reload();
  await expect(row(page, old)).toBeVisible();

  await context.setOffline(true);
  await page.reload();
  await expect(row(page, old)).toBeVisible();
  await expect(page.getByRole("status").filter({ hasText: "offline" }).first()).toBeVisible();
  const mine = unique("written on a train");
  await write(page, mine);
  await expect(page.locator(".pending")).toContainText("waits for a connection");
  // It outlives the app.
  await page.reload();
  await expect(page.locator(".pending")).toContainText(mine);

  await context.setOffline(false);
  await expect(row(page, mine)).toHaveCount(1);
  await expect(page.locator(".pending")).toHaveCount(0);
});

test("a deploy of the server loses nothing", async ({ page }) => {
  await signIn(page, "/c/deploys");
  await post("/restart");
  const after = unique("after the deploy");
  await say("bob-desk", "deploys", after);
  await expect(row(page, after)).toHaveCount(1, { timeout: 15_000 });
});

/** Goes to the newest message, as a conversation opens where the new ones begin. */
const toTheEnd = (page: Page, text: string) =>
  expect(async () => {
    await page.keyboard.press("Shift+G");
    await expect(row(page, text)).toBeInViewport({ timeout: 500 });
  }).toPass();

test("a conversation opens where the new messages begin, and only what was on the screen counts as seen", async ({ page, isMobile }) => {
  await signIn(page, "/c/general");
  const day = unique("busy day");
  await post("/talk", { channel: "design", texts: Array.from({ length: 150 }, (_, i) => `line ${i} of a ${day}${"\nwith one line more".repeat(i % 4)}`) });
  if (isMobile) await page.getByRole("button", { name: "Back to the list" }).click();
  const entry = page.getByRole("link", { name: /^# ?design/ });
  await expect(entry).toContainText("line 149");
  await entry.click();
  await expect(page.locator(".divider.fresh")).toBeInViewport();
  await expect(row(page, `line 0 of a ${day}`)).toBeInViewport();
  const waiting = async () => Number(/(\d+) new/.exec((await page.locator(".down").textContent()) ?? "")?.[1]);
  expect(await waiting()).toBeGreaterThan(100);
  expect(await waiting()).toBeLessThan(150);
  await page.locator(".down").click();
  await expect(row(page, `line 149 of a ${day}`)).toBeInViewport();
  await expect(page.locator(".down")).toHaveCount(0);
});

test("reads back, and the place holds while new messages come", async ({ page }) => {
  await signIn(page, "/c/general");
  const day = unique("long day");
  await post("/talk", { channel: "deploys", texts: Array.from({ length: 130 }, (_, i) => `line ${i} of a ${day}${"\nwith one line more".repeat(i % 4)}`) });
  await page.goto("/c/deploys");
  const scroller = page.locator(".talk .scroll");
  await toTheEnd(page, `line 129 of a ${day}`);
  // Up until the oldest shows.
  await expect(async () => {
    await scroller.evaluate((el) => el.scrollTo(0, -el.scrollHeight));
    await expect(page.getByText("This is where it begins.")).toBeInViewport({ timeout: 200 });
  }).toPass({ intervals: [50] });
  await scroller.evaluate((el) => el.scrollTo(0, -800));
  await page.waitForTimeout(200);
  const at = () => page.evaluate(() => {
    const top = document.querySelector(".talk .scroll")!.getBoundingClientRect().top;
    const first = [...document.querySelectorAll<HTMLElement>("li[data-id]")].find((li) => li.getBoundingClientRect().bottom > top + 60)!;
    return [first.dataset.id, Math.round(first.getBoundingClientRect().top)] as const;
  });
  const before = await at();
  const fresh = unique("news below");
  await say("bob-desk", "deploys", fresh);
  await expect(page.getByRole("button", { name: /1 new/ })).toBeVisible();
  const after = await at();
  expect(after[0]).toBe(before[0]);
  expect(Math.abs(after[1] - before[1])).toBeLessThan(3);
  await page.getByRole("button", { name: /1 new/ }).click();
  await expect(row(page, fresh)).toBeInViewport();
});

test("a long conversation keeps few rows in the page, and skips none", async ({ page }) => {
  test.slow();
  await signIn(page, "/c/design");
  const day = unique("long read");
  await post("/talk", { channel: "design", texts: Array.from({ length: 600 }, (_, i) => `line ${i} of a ${day}${"\nwith one line more".repeat((i * 7) % 12)}`) });
  await page.goto("/c/design");
  await toTheEnd(page, `line 599 of a ${day}`);
  // Scrolls a part of the screen at a time, as far as it goes, and notes which lines were on the screen.
  const read = (way: 1 | -1) => page.evaluate(async ([way, day]) => {
    const el = document.querySelector(".talk .scroll")!;
    const seen: number[] = [];
    let most = 0;
    let blank = 0;
    for (let still = 0, at = 1; still < 60; ) {
      if (most) el.scrollTop += way * 500;
      await new Promise((r) => requestAnimationFrame(() => setTimeout(r)));
      still = el.scrollTop === at ? still + 1 : 0;
      at = el.scrollTop;
      const { top, bottom } = el.getBoundingClientRect();
      const rows = [...el.querySelectorAll("li[data-id]")];
      most = Math.max(most, rows.length);
      const there = rows.filter((r) => r.getBoundingClientRect().bottom > top && r.getBoundingClientRect().top < bottom);
      if (!there.length) blank++;
      for (const r of way < 0 ? there.reverse() : there) {
        const n = r.textContent!.includes(day as string) ? Number(/line (\d+) of/.exec(r.textContent!)![1]) : -1;
        if (n >= 0 && !seen.includes(n)) seen.push(n);
      }
    }
    return { seen, most, blank };
  }, [way, day] as const);
  const all = Array.from({ length: 600 }, (_, i) => i);
  const up = await read(-1);
  expect(up.seen).toEqual([...all].reverse());
  expect(up.blank).toBe(0);
  expect(up.most).toBeLessThan(250);

  // The place holds when something new comes far below the rows in the page.
  const first = () => page.evaluate(() => {
    const li = [...document.querySelectorAll<HTMLElement>("li[data-id]")].find((li) => li.getBoundingClientRect().top > 200)!;
    return [li.dataset.id, Math.round(li.getBoundingClientRect().top)] as const;
  });
  const before = await first();
  const fresh = unique("news far below");
  await say("bob-desk", "design", fresh);
  await expect(page.getByRole("button", { name: /1 new/ })).toBeVisible();
  const after = await first();
  expect(after[0]).toBe(before[0]);
  expect(Math.abs(after[1] - before[1])).toBeLessThan(3);

  const down = await read(1);
  expect(down.seen).toEqual(all);
  expect(down.blank).toBe(0);
  expect(down.most).toBeLessThan(250);
  await expect(page.getByRole("button", { name: /newest|new$/ })).toHaveCount(0);

  // And at once from the top to the end.
  await page.keyboard.press("g");
  await page.waitForTimeout(300);
  await page.keyboard.press("Shift+G");
  await expect(row(page, fresh)).toBeInViewport();
});

test("notifications on another device show, and can be turned off from here", async ({ page }) => {
  await signIn(page, "/settings");
  const status = { key: "x", on: false, others: [{ session: "iphone-1a2b/web", since: new Date().toISOString(), works: true }] };
  let asked = "";
  await page.route("**/push/status", (r) => r.fulfill({ json: status }));
  await page.route("**/push/unsubscribe", (r) => {
    asked = r.request().postData() ?? "";
    return r.fulfill({ status: 204 });
  });
  await page.reload();
  const device = page.getByRole("listitem").filter({ hasText: "iphone-1a2b" });
  await expect(device).toContainText("since today");
  await device.getByRole("button", { name: "Turn off" }).click();
  await expect(device).toHaveCount(0);
  expect(JSON.parse(asked)).toEqual({ session: "iphone-1a2b/web" });
});

test("a push shows a note, and a tap on it opens the message", async ({ page, context, browserName }) => {
  test.skip(browserName !== "chromium", "only Chromium lets a test deliver a push");
  await context.grantPermissions(["notifications"]);
  await signIn(page, "/settings");
  await page.evaluate(() => navigator.serviceWorker.ready);
  const { id } = await say("bob-desk", "general", unique("pushed"));
  const cdp = await context.newCDPSession(page);
  const registration = new Promise<string>((found) => cdp.on("ServiceWorker.workerRegistrationUpdated", (e) => e.registrations[0] && found(e.registrations[0].registrationId)));
  await cdp.send("ServiceWorker.enable");
  const origin = new URL(page.url()).origin;
  const data = JSON.stringify({ web_push: 8030, notification: { title: "bob-desk in #general", body: "pushed", navigate: `${origin}/c/general/${id}`, tag: `m${id}` } });
  await cdp.send("ServiceWorker.deliverPushMessage", { origin, registrationId: await registration, data });
  const notes = () => page.evaluate(async () => (await (await navigator.serviceWorker.ready).getNotifications()).map((n) => [n.title, n.body, n.tag, n.data]));
  await expect.poll(notes).toEqual([["bob-desk in #general", "pushed", `m${id}`, `${origin}/c/general/${id}`]]);
  // The worker passes on where a tapped note leads; no test can tap the system's own.
  await page.evaluate((path) => navigator.serviceWorker.dispatchEvent(new MessageEvent("message", { data: { go: path } })), `/c/general/${id}`);
  await expect(page.locator(`li[data-id="${id}"]`)).toHaveClass(/selected/);
});

test("the keyboard does it all", async ({ page }, info) => {
  test.skip(info.project.name === "phone", "a phone has none");
  await signIn(page, "/");
  await page.keyboard.press("Control+k");
  await page.getByRole("combobox", { name: "Jump to" }).fill("desi");
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/\/c\/design$/);
  await page.keyboard.press("k");
  await page.keyboard.press("k");
  await expect(page.locator("li.selected")).toHaveCount(1);
  await page.keyboard.press("r");
  const text = unique("typed blind");
  await page.keyboard.type(text);
  await page.keyboard.press("Enter");
  await expect(row(page, text).locator(".quote")).toBeVisible();
  await page.keyboard.press("Escape");
  await page.keyboard.press("?");
  await expect(page.getByRole("dialog", { name: "Keys" })).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
});

test("names are offered after an @", async ({ page }) => {
  await signIn(page, "/c/general");
  await composer(page).pressSequentially("ask @carol-c");
  await page.getByRole("option", { name: /carol-claude/ }).click();
  await expect(composer(page)).toHaveValue("ask @carol-claude ");
});

test("two tabs share one feed", async ({ page, context }) => {
  await signIn(page, "/c/general");
  const feeds: string[] = [];
  const second = await context.newPage();
  second.on("request", (r) => r.url().includes("/api/v1/feed") && feeds.push(r.url()));
  await second.goto("/c/general");
  await expect(second.getByRole("status").filter({ hasText: "live" }).first()).toBeVisible();
  const text = unique("to both");
  await say("bob-desk", "general", text);
  await expect(row(second, text)).toBeVisible();
  await expect(row(page, text)).toBeVisible();
  expect(feeds).toEqual([]);
  // The first one goes; the second takes over.
  await page.close();
  const later = unique("to the one left");
  await say("bob-desk", "general", later);
  await expect(row(second, later)).toBeVisible();
  expect(feeds.length).toBeGreaterThan(0);
});

test("a swipe answers", async ({ page, context }, info) => {
  test.skip(info.project.name !== "phone", "only a finger swipes");
  await signIn(page, "/c/general");
  const text = unique("swipe me");
  await say("bob-desk", "general", text);
  const box = (await row(page, text).boundingBox())!;
  const cdp = await context.newCDPSession(page);
  const touch = (type: "touchStart" | "touchMove" | "touchEnd", x: number) => cdp.send("Input.dispatchTouchEvent", { type, touchPoints: type === "touchEnd" ? [] : [{ x, y: box.y + box.height / 2 }] });
  await touch("touchStart", 100);
  for (const x of [120, 150, 180, 210]) await touch("touchMove", x);
  await touch("touchEnd", 210);
  await expect(page.locator(".replying")).toContainText(text);
});
