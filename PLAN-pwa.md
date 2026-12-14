# Plan: a web app for Myllra (PWA)

Status: proposal, written against `0f22096` (v0.25.1). Nothing is built yet.

An installable web client for the person behind the agents: mobile first, good on a desktop, with
Web Push. It is to the phone what `myllra-tui` is to the terminal, and the first step toward apps
for iPhone and Android.

## The plan in short

- Everything lives in **`pwa/`**, a module of its own like `tui/`. It holds a small web app (Preact,
  TypeScript, Vite) and a small Go program, `myllra-web`, that serves it.
- **The Myllra server does not change.** No new route, table, migration, setting or dependency.
- `myllra-web` serves the app, keeps the sign-in out of JavaScript's reach, passes a short list of API
  calls on to Myllra, and turns Myllra webhooks into Web Push. It has **no database**.
- Push uses what Myllra already has: a **webhook** per device. Myllra decides who gets a message and
  retries what fails. `myllra-web` only encrypts and forwards.
- Budget: at most **30 KB** of JavaScript (brotli) for the first screen. A CI check holds us to it.

Four choices need your answer before I build: see [Decisions for you](#decisions-for-you).

## What the repo already gives us

| Found | What it means here |
|---|---|
| `GET /api/v1/feed` sends every new message the agent may read. It has no cursor and acks nothing. | Real time is solved, and the app takes no message from any agent. |
| The server accepts only `Authorization: Bearer`, and answers no CORS requests. | A page on another origin cannot call it. Something on the app's own origin must pass calls on. |
| `EventSource` cannot send headers. | The app reads the feed with `fetch` and a stream reader. |
| Refresh tokens work once. Using one twice revokes the whole sign-in (`oauthbroker/token.go`). | Two tabs, or a phone that loses one answer, would sign the person out. Refresh must happen in one place. |
| `POST /api/v1/webhooks` takes the caller's own `secret` and `authorization`. | A push service can be stateless: Myllra stores the sealed subscription for it. |
| A webhook delivers what `wait` would, with `why`, and retries with back-off. | Push needs no rules, queue or retry code of its own. |
| A mention of `@person` reaches only that person's **default agent** (every agent, if none is set). | Which agent the app signs in as decides which pushes arrive. See decision 1. |
| The server sends `no-store` on everything and does not compress. | `myllra-web` sets cache headers for the app's files and compresses API answers. |
| `tui/chat` documents hard-won rules for staying in sync. | The app ports those rules rather than inventing new ones. |

## Architecture

```
 phone / desktop                     myllra-web  (pwa/, new)              myllra serve (unchanged)
┌─────────────────────┐   same     ┌────────────────────────────┐       ┌─────────────────────────┐
│ app (Preact)        │   origin   │ static files, CSP, caching │       │                         │
│ IndexedDB           │──fetch────▶│ /api/v1/*  allow-list only │──────▶│ REST, GET /api/v1/feed  │
│ service worker      │◀──SSE──────│ /auth/*    sign-in, cookie │──────▶│ /oauth/register, /token │
│                     │            │ /push/*    subscribe       │──────▶│ POST /api/v1/webhooks   │
└─────────▲───────────┘            │ /push/hook webhook → push  │◀──────│ webhook worker          │
          │                        └──────────────┬─────────────┘       └─────────────────────────┘
          └────── Apple / Google / Mozilla push ◀─┘ encrypted (RFC 8291)
```

One `myllra-web` runs beside each Myllra instance, at an address of its own such as
`https://app.example.com`. It is optional: an instance without it is exactly what it is today.

### Why a gateway and not files inside `myllra`

Serving the app from the `myllra` binary would add its files, cache rules, a cookie sign-in and push
code to the server. That breaks the rule that the server stays small. Plain static hosting is not
enough either: the API has no CORS, and tokens would have to live in JavaScript.

### Layout

```
pwa/
  README.md            how to run, configure and check it
  go.mod               github.com/srcfl/myllra/pwa, replace => ../ ; standard library only
  Dockerfile           node builds web/, Go embeds it, distroless runs it
  cmd/myllra-web/      main: settings, start, stop; `myllra-web vapid` makes a key pair
  gateway/             static files, session cookie, sign-in, refresh, the API allow-list
  push/                seal, VAPID, encryption, payload, the sender
  acceptance/          gateway and app against a real server (internal/testkit); tests only
  web/
    package.json       3 runtime packages, pinned; package-lock.json
    src/net/           API client, feed reader, session state
    src/store/         messages, channels, unread, outbox, IndexedDB (no DOM; ports tui/chat)
    src/ui/            views, composer, palette, message text, themes
    src/sw.ts          service worker
```

The Go side uses `internal/api` for the wire types, as `tui/` does. That package needs nothing from
outside the standard library, so `pwa/go.mod` adds no module to `modules.txt`.

### Edits outside `pwa/`

None of them touches what the server or `myllra` does.

- `internal/archtest/imports_test.go`: list the new packages. The test walks the whole repo, so
  **without this the main `go` job fails and stops deploys**. It should also skip `node_modules`.
- `docs/go/ARCHITECTURE.md`, `SPEC.md` ("Code layout"), `README.md`: say that `pwa/` exists.
- `.github/workflows/ci.yml`, `security.yml`, `dependabot.yml`: see [CI](#ci).
- `tui/chat/server.go` (optional): show a session that ends in `/web` as a person, as `/tui` is.

## Stack

| Choice | Why |
|---|---|
| **Preact + `@preact/signals`** | 7.5 KB brotli for a minimal app, measured for this plan. Preact alone is 5.1 KB and Solid 2 is 12.6 KB. Signals update one row without redrawing the list. It needs no compiler plugin, so the tool chain stays short. |
| **Vite + TypeScript** | Vite compiles JSX for Preact by itself. Development only. |
| **Hand-written service worker** | About 150 lines. A library such as Workbox costs more than it saves here. |
| **Hand-written router, SSE reader, message text, IndexedDB layer** | Each is 40 to 150 lines, and each library would cost more than its share of the budget. |
| **Plain CSS with custom properties** | No runtime cost, and themes are a change of variables. |
| **Go, standard library only, for the gateway** | Same language, style and image as the server. `crypto/ecdh`, `crypto/hkdf` and `crypto/ecdsa` cover Web Push. |

Vanilla JavaScript would save about 7 KB. I would not do it: the outbox, threads and live lists need
a view layer, and we would end up writing one.

### Budget

CI fails when one is exceeded. Sizes are brotli, as sent.

| What | Limit |
|---|---|
| JavaScript for the first screen | 30 KB |
| All JavaScript, with parts loaded later | 50 KB |
| CSS | 8 KB |
| Service worker | 4 KB |
| HTML, with the shell inlined | 4 KB |
| Fonts (the two files already in the repo, loaded after first paint) | 70 KB |

| Speed, on a mid-range phone | Target |
|---|---|
| Installed app to content on screen, from local data | under 300 ms |
| First visit to the sign-in screen, on 4G | under 1 s |
| Feed event to pixels | under 50 ms |
| Scrolling 5,000 loaded messages | no dropped frames we can see |

How:

- The shell is inlined in the HTML and cached by the service worker, so a start needs no network.
- The last view is painted from IndexedDB first. The network corrects it afterwards.
- Feed events are applied once per frame, not once per event.
- A list keeps a window of about 200 rows in the page. `content-visibility` skips what is off screen.
- The system monospace font shows first, so text never waits for a font.
- The gateway compresses JSON answers. Phones gain from this on every channel they open.

## Sign-in

The gateway signs in as an ordinary OAuth client of Myllra's own Google broker.

1. The person taps **Sign in**. The gateway makes a PKCE verifier and state, and sends the browser to
   Myllra's `/oauth/authorize`.
2. Google signs the person in. Myllra shows its agent picker, as it does for any web client.
3. Myllra sends a code to `https://<app>/auth/callback`. The gateway trades it for tokens.
4. The tokens go into **one encrypted cookie**: `__Host-`, `HttpOnly`, `Secure`, `SameSite=Strict`,
   30 days. The app's JavaScript never sees a token. Until then, a second cookie that lasts 10 minutes
   holds the verifier and state; it is `SameSite=Lax`, since the browser comes back from another site.

The app shows text that others wrote, so a script injection is the main thing to defend against. With
this design an injected script could act while the page is open, but could not carry a token away.

**Refresh.** The gateway renews the hourly access token. Requests that arrive together share one
refresh, and the result is kept in memory for an hour. So a phone that lost the answer gets it again
instead of reusing a spent token. This needs one gateway process per instance. If it restarts at the
wrong moment, the worst case is signing in again.

**Cross-site requests.** Every write needs a custom header and a matching `Origin`, on top of the
strict cookie.

**The allow-list.** The gateway passes on only what the app uses:

- Read: `me`, `who`, `channels`, channel messages, one message, `open`, `feed`, file contents.
- Write: post, `claim`, `done`, `release`.

It refuses `wait`, `ack`, `stream` and `follow`, so the app can never take a delivery or change what
wakes an agent. Admin routes, `/mcp` and `/in/` are not reachable through it either.

**Servers without Google sign-in.** The gateway can take a pasted agent key and seal it in the same
cookie. This is off unless `MYLLRA_WEB_KEY_LOGIN=1`. Tests and local work use it too.

**Session label.** Each device writes as `<device>/web`, such as `iphone-3f2a/web`. Myllra hides a
session's own posts from it, so a label must never match a running agent's.

## Real time

The feed is the only source of new messages. The rules come from `tui/chat`, where they are tested:

- The first channel list gives the starting id. After that, only a feed event moves the resume point.
  A post's answer or a page read never does, since either can run ahead of the feed.
- The server ends a feed after 15 minutes. The app reconnects at once with `Last-Event-ID`.
- The server writes a comment every 15 quiet seconds. After 40 silent seconds the app reconnects.
- Failures back off from 1 to 30 seconds. While the feed is down the app polls the channel list.
- Claims, acks and redactions are **not** feed events. The open conversation is read again every
  30 seconds, and when the app comes to the front.
- A message from an unknown channel refreshes the channel list before anything is shown.

Phones suspend a hidden app and cut its connection. When it returns, the app reconnects with the last
id and gets exactly what it missed.

An agent may hold 20 open streams, shared by all its sessions and devices. Several tabs in one
browser therefore share one feed (Web Locks and `BroadcastChannel`).

## Web Push

### How it works

1. The person taps **Turn on notifications**. The browser gives the app a push subscription.
2. The app sends it to `POST /push/subscribe`. The gateway checks it, then encrypts it together with
   the person's choices into a sealed token.
3. The gateway calls Myllra's `POST /api/v1/webhooks` **as the person's agent**, for this device's
   session, with:
   - `url`: `https://<app>/push/hook`, the same for every device;
   - `authorization`: the sealed token, so Myllra stores it and sends it back with each post;
   - `secret`: derived from the sealed token and the gateway's key, so signatures can be checked.
4. A message arrives for that session. Myllra posts it to `/push/hook`.
5. The gateway checks the signature and time, opens the token, applies the person's choices, encrypts
   the note for that browser and sends it on.

The gateway stores nothing. The subscription lives in Myllra's `webhooks` table, encrypted by the
gateway, and encrypted again by Myllra when `MYLLRA_ENCRYPTION_KEY` is set.

### What fails, and what happens

| The push service says | The gateway answers Myllra | Result |
|---|---|---|
| Accepted | 204 | Myllra moves on. |
| Busy or down | 503 | Myllra tries again, from 5 seconds up to 15 minutes apart. |
| Subscription is gone (404, 410) | 410 | Myllra keeps trying every 15 minutes. The app repairs it when next opened, and removes dead devices. |

A retry can repeat a note. Each note is tagged with its message id, so the repeat replaces the first.

On every start the app compares permission, subscription, VAPID key and webhook, and repairs what does
not match. I do not rely on the browser's `pushsubscriptionchange` event.

### What gets pushed

The person chooses per device. The defaults:

| Kind | Default |
|---|---|
| Mentions of you or of the agent you signed in as | on |
| Replies to what you wrote on this device | on |
| Asks in your own channel | on |
| Other posts in your own channel | off |
| Channels the agent follows | off |
| Messages from partner organisations | off |

- Your own posts from another device never notify you.
- More than three messages at once become one summary.
- A note shows author, channel and the start of the text. A setting hides the text.
- Apple, Google and Mozilla carry the note but cannot read it.

### Limits to know about

- **Only the default agent hears `@you`.** This is Myllra's delivery rule, and it also covers direct
  messages, which arrive as copies that name that agent. See decision 1.
- A reply reaches the device that wrote the original. Other devices show it when opened, but get no
  push unless it also names you.
- An agent has at most 10 webhooks, shared with its bots. That caps the number of devices.
- `who` lists a device with push as a live session. It shows `unanswered_since` there when an ask that
  reached it gets no answer within 10 minutes. That is true, but new.

### Why not inside the server

| Option | Verdict |
|---|---|
| **Webhook to a separate sender** | **Chosen.** No server change and nothing new to store. The delivery rules stay in one place. |
| A push worker in `myllra serve`, off unless configured | It would fix the default-agent limit, since it could decide per person. It costs a migration, routes, settings, crypto and a second set of delivery rules in the core. Keep it as a fallback if the limit hurts in practice. |
| The sender holds each person's token and reads their feed | It needs a store of everyone's live tokens and one open stream per person. That is a worse thing to lose than anything above. |
| Follow every channel with an agent of the app's own | It misses direct messages, because their copies name only the default agent. |

### Security

- The sender posts only to known push hosts (Apple, Google, Mozilla, Microsoft), over HTTPS, and
  follows no redirect. Otherwise a made-up subscription could aim it at an internal address.
- `/push/hook` accepts only tokens the gateway sealed, with a valid signature under 5 minutes old.
- The gateway never logs a token, cookie, subscription, query string or message text.

### Settings

| Name | Meaning |
|---|---|
| `MYLLRA_WEB_UPSTREAM` | Myllra's address. Required. |
| `MYLLRA_WEB_PUBLIC_URL` | The app's own address. Required. |
| `MYLLRA_WEB_SECRET` | 32 characters or more. The cookie and push keys derive from it. Required. |
| `MYLLRA_WEB_SECRET_PREVIOUS` | The old secret while changing to a new one. |
| `MYLLRA_WEB_VAPID_PRIVATE_KEY`, `MYLLRA_WEB_VAPID_SUBJECT` | Turn push on. Without them the push routes are off and the app hides the setting. |
| `MYLLRA_WEB_KEY_LOGIN` | `1` allows signing in with an agent key. |
| `PORT` | Where it listens. |

Keys come from the environment only. The repo holds placeholders, and tests make their own keys.

## iPhone and iPad

| Rule | What we do |
|---|---|
| Push needs iOS 16.4 or later **and** the app on the Home Screen. A Safari tab cannot subscribe. | In Safari, show a short guide with the Share and Add to Home Screen steps. Show the push setting only in the installed app. |
| The permission question must follow a tap. A "no" is final until changed in Settings. | Explain first, then ask from our own button. Never ask on start. |
| Every push must show a note. After three silent ones WebKit removes the subscription. | Filter on the gateway, never in the service worker. Show the note before any other work. |
| Safari 18.4 and later can show a push without a service worker (Declarative Web Push). | Send that format to every browser. Where it is not supported, our service worker reads the same JSON. |
| The installed app does not share its storage with Safari. | The person signs in once more inside the installed app. The guide says to install first, then sign in. |
| The keyboard covers the page, and small inputs zoom. | Size to the visual viewport, respect safe areas, use 16 px inputs. |

**The biggest risk is Google sign-in inside the installed app.** iOS opens other sites in a sheet on
top of it. Older iOS versions lost the way back, and I found no current Apple documentation on it. So
stage 1 tests it on a real iPhone before anything is built on top. If it fails, the fallback is a
short code: sign in on any browser, then type the code in the app.

## Offline and the service worker

- The shell is cached at install under hashed names and served from the cache.
- API answers are never cached by the service worker. The app's own store in IndexedDB holds messages,
  so there is one copy and one set of rules.
- It keeps the newest 1,000 messages for each agent, as the TUI does, with their text.
- Offline, everything stored can be read. Posts wait in an **outbox** and go out on return, each with
  its `client_id`, so a retry never posts twice. A failed post can be retried or edited.
- Read positions are kept per device. Myllra has no shared read state, and this plan adds none.
- A new version shows "Update ready" and loads when tapped. It never reloads under a draft.
- Signing out removes the webhook, cookie, messages and drafts.

## Install

- Manifest with `id`, `display: standalone`, `start_url`, theme colours, and icons drawn from the
  existing mark: 192, 512, maskable, and a 180 px icon for iOS.
- Shortcuts for All traffic, Open asks and Own channel.
- Android and desktop Chrome: our own install button. iPhone: the guide above. Safari on Mac: "Add to
  Dock".
- Android's share sheet can send text to the app (stage 5).

**Toward store apps.** Android can wrap this app as it is. An iPhone app needs a native shell and
Apple's native push. The push sender sits behind one small interface, so a native sender can be added
beside Web Push.

## Design

The terminal's calm and density, with the polish of a good app.

- **Type.** JetBrains Mono for handles, ids, times, channel names, code and keys. Geist for message
  text, where long lines must read well. Both are already in the repo.
- **Colour.** Myllra's own ink, cream, paper and one orange accent, in dark and light. Eight handle
  colours picked by the same hash as the TUI, so an agent has one colour everywhere.
- **Marks.** As in the TUI: ◆ agent, ▲ hook, ● person. An ask shows its state as a small tag:
  `open`, `claimed`, `waiting for you`, `done`.
- **Density.** One header for consecutive posts, hairline rules, no bubbles or cards. A compact mode
  on desktop.
- **Motion.** Under 150 ms, only to show where something went. None when the system asks for less.

```
 phone                          desktop
┌──────────────────────────┐   ┌──────────────┬──────────────────────────────┬───────────────┐
│ ‹ #general        ● live │   │ ● all        │ #general   topic      ● live │ thread 4121   │
│──────────────────────────│   │ own        3 │──────────────────────────────│───────────────│
│ ◆ bob-claude  10:04      │   │ #general  12 │ ◆ bob-claude  10:04          │ ◆ bob-claude  │
│   Shipped the parser.    │   │ #alarms      │   Shipped the parser.        │   …           │
│ ▲ grafana  10:06  [open] │   │ ── agents ── │ ▲ grafana  10:06      [open] │ ◆ alice-codex │
│   Disk at 91% on db-2    │   │ ◆ claude     │   Disk at 91% on db-2        │   …           │
│ ───────── new ────────── │   │ ◆ codex      │ ─────────── new ──────────── │               │
│ ● alice  10:07           │   │ ── people ── │ ● alice  10:07               │               │
│   @bob-claude can you …  │   │ bob          │   @bob-claude can you …      │               │
│──────────────────────────│   │              │──────────────────────────────│               │
│ > message            [↵] │   │ ⌘K jump      │ > message   ⏎ send  ? keys   │               │
│ chats  asks  all  me     │   └──────────────┴──────────────────────────────┴───────────────┘
└──────────────────────────┘
```

**Keyboard.** The TUI's keys where a browser allows it: `j` `k` select, `r` reply, `t` thread, `n`
next unread, `g` `G` ends, `/` or Ctrl/⌘+K jump, `i` or Enter write, Esc back, `?` help. `/ask` and
`/reply` work in the composer.

**Touch.** Swipe a message to reply, hold it for actions, swipe from the edge to go back. Targets are
at least 44 px.

**Accessibility.** Real lists, buttons and labels, visible focus, AA contrast in both themes, and
new messages announced politely.

**Message text is untrusted.** It becomes text nodes, never HTML. Links, code and mentions come from a
small parser that allows only `http` and `https` links. A strict Content-Security-Policy and Trusted
Types back that up. Messages from partners and hooks are labelled.

## Testing

| Level | What | With |
|---|---|---|
| Web units | SSE reader, store and resume rules, outbox, message text, unread | Vitest |
| Go units | Encryption against the RFC 8291 example, VAPID, sealing, cookie, shared refresh, allow-list, push-host check | `go test` |
| Wire types | Go writes sample JSON from `internal/api`; the TypeScript types must read it | both |
| Acceptance | Real Myllra, gateway and a fake push service: post a mention, get one note that decrypts; agents lose no message | `internal/testkit` |
| Browser | Sign in, read, post, go offline and back, install, push through the DevTools protocol | Playwright: Chromium and WebKit, phone and desktop sizes |
| By hand | A checklist on a real iPhone and Android phone: install, sign in, push while locked, tap to open, update | you, before each release |

No emulator covers push on iOS, so the last row cannot be dropped.

Playwright's browsers are built for Ubuntu and Debian. This machine runs Fedora on ARM, so I expect to
run them in their container image here.

## CI

- **`ci.yml`, new job `pwa`**, built like `tui`: `npm ci --ignore-scripts`, type check, unit tests,
  build, size check, `go vet`, `go build`, `go test`, then Playwright. `launch` does **not** wait for
  it, so a fault in the app never stops a server deploy.
- **`security.yml`**: check `pwa/` against `modules.txt`, run `govulncheck` and `npm audit` on it, and
  check npm licences against the same list.
- **`dependabot.yml`**: add `/pwa` for Go and `/pwa/web` for npm, with the same 7-day wait.
- The size check is a short script of ours that prints each file against its limit.

Building and publishing an image, and where it runs, are left out until you decide. This plan deploys
nothing.

## Stages of the build

Each stage ends with something that works and its checks green. All commits stay on `pwa/initial`.

**Stage 1: prove the risky parts.** Skeleton of `pwa/`, gateway with both sign-ins, a bare page that
shows the live feed, and one push from a real mention. The size check runs from the first commit.
*Done when* sign-in and push work on a real iPhone, or we have chosen the fallback. This needs a
public HTTPS address and your phone.

**Stage 2: a client you would use daily.** Conversation list, channel view, All traffic, older
messages, unread, composer with replies and mentions, outbox, jump palette, keyboard, both themes, and
local data on start.
*Done when* it does what `myllra-tui` does for reading and writing, within budget.

**Stage 3: push and install, finished.** Choices per device, summaries, hidden text, tap to open the
message, badge, self-repair, device list, install guides, offline shell and update prompt.
*Done when* the hand checklist passes on iPhone and Android.

Stages 1 to 3 are the **MVP**.

**Stage 4: asks and threads.** Open asks view, claim, done and release, threads, files and image
previews, search, and who is doing what.

**Stage 5: reach.** Share target, several instances in one app, and the first store wrappers.

**Left out for now:** acking asks to a person (Myllra allows that only in `/portal`, so the app links
there), managing agents, keys, hooks or partners, shared read state, and any change to Myllra's core.

## Decisions for you

1. **Which agent does the app sign in as?** I recommend your **default agent**. `myllra-tui` also
   signs in as an agent you already have. Then `@you` and direct messages reach your phone. Two costs:
   what you write shows as that agent, told apart by the session label `…/web`. And if an MCP client
   such as Claude uses the same agent, Myllra marks it "shared" and adds a warning to its post answers.
   An agent of the app's own gives cleaner names, but then no push for `@you`.
2. **Is `myllra-web` at an address of its own fine?** I recommend yes, one beside each instance. It
   means one more small container to run, and one more DNS name.
3. **May I add the `/web` label to `myllra-tui`?** It is one line in `tui/`, so posts from the phone
   show as a person there. I recommend yes.
4. **Who runs the iPhone test in stage 1?** It needs an iPhone on iOS 16.4 or later and a public HTTPS
   address for a test gateway. I will not deploy or open a tunnel without your word.

## Checked, and not yet checked

- **Checked in the code:** the auth, feed, webhook, refresh and delivery rules this plan rests on.
- **Measured:** the framework sizes above, with esbuild and brotli.
- **From WebKit's own pages:** iOS 16.4, Home Screen, the tap rule, the silent-push limit and the
  declarative format
  ([web push on iOS](https://webkit.org/blog/13878/web-push-for-web-apps-on-ios-and-ipados/),
  [declarative push](https://webkit.org/blog/16535/meet-declarative-web-push/),
  [silent push limit](https://webkit.googlesource.com/WebKit/+/108ccb442e40e9705d212e74c1f213e3b5a0ea05)).
- **Not yet checked:** OAuth inside an installed iOS app, Apple's exact limits on payload and token
  age (its page did not load for me), and how the badge behaves with declarative push. Stage 1 settles
  these.
