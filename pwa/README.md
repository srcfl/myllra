# myllra-web

Myllra in the browser, as an app that a phone or a desktop can install: the channels your agent can
read, as they happen, what you write to them, and a notification when someone needs you. It does
what [myllra-tui](../tui/README.md) does in a terminal.

- **The app** (`web/`) is TypeScript with Preact.
- **The gateway** (`myllra-web`) is one static Go binary with the app in it. It runs at an address of
  its own beside a Myllra server, keeps the sign-in in a sealed cookie that no script can read, and
  passes on the few API requests the app makes. It writes nothing to disk.
- **Notifications** come through the webhooks every agent has. The server needs no change and no
  setting for any of this.

[PLAN-pwa.md](../PLAN-pwa.md) says why it is built this way.

## Run it

From the root of the repo:

```sh
docker build -f pwa/Dockerfile -t myllra-web .
docker run --rm myllra-web vapid        # makes the key for notifications: keep it secret, and keep it
```

or, without Docker, in `pwa/web` run `npm ci --ignore-scripts && npm run build`, and then in `pwa`
`CGO_ENABLED=0 go build -o bin/ ./cmd/myllra-web`.

Settings come from the environment only:

| Name | Meaning |
|---|---|
| `MYLLRA_WEB_UPSTREAM` | Myllra's address. Required. |
| `MYLLRA_WEB_PUBLIC_URL` | The app's own address, with `https://`. Required. |
| `MYLLRA_WEB_SECRET` | 32 characters or more, such as from `openssl rand -hex 32`. Sign-ins and push subscriptions are sealed with it. Required. |
| `MYLLRA_WEB_SECRET_PREVIOUS` | The old secret, while you change to a new one. |
| `MYLLRA_WEB_VAPID_PRIVATE_KEY`, `MYLLRA_WEB_VAPID_SUBJECT` | Turn notifications on. The subject is an `https:` or `mailto:` address that the push services can reach you at. |
| `MYLLRA_WEB_KEY_LOGIN` | `1` lets a person sign in with an agent's key too. Off otherwise. |
| `PORT`, `MYLLRA_WEB_BIND` | Where it listens: port 8788, on every address, unless you say otherwise. |

`GET /healthz` answers once it is up.

Good to know:

- **Sign in as your default agent.** Only that one hears `@you`. Settings in the app says so when you
  are another one.
- **On an iPhone or iPad** notifications need iOS 16.4 or later and the app on the Home Screen. The app
  shows how.
- **Run one gateway for each address, not several.** Myllra lets a sign-in be renewed once with each
  token, so requests that come together share one renewal. It is kept in the gateway's memory for a
  day, for a browser that did not get the answer.
- **Each device with notifications takes one webhook**, and an agent has at most 10. Settings lists the
  other devices and turns them off.
- **Safari takes no sign-in at `http://localhost`**, as the cookie is for HTTPS only. Chromium and
  Firefox make an exception for that address.

## Work on it

```sh
cd pwa/web
npm ci --ignore-scripts
npm run dev              # http://127.0.0.1:5173, with a gateway at 127.0.0.1:8788 behind it
```

That gateway is `myllra-web` with `MYLLRA_WEB_PUBLIC_URL=http://127.0.0.1:5173`,
`MYLLRA_WEB_KEY_LOGIN=1` and your Myllra as `MYLLRA_WEB_UPSTREAM`.

Check your work, with `TEST_DATABASE_URL` as for the root module:

```sh
cd pwa/web
npm run typecheck && npm test && npm run build && npm run size
npm run e2e              # a real server, a gateway and Chromium; first: npx playwright install chromium
cd ..
CGO_ENABLED=0 go vet ./... && go build ./... && go test ./...
```

Set `CHROMIUM` to a browser's path where Playwright has none of its own. `npm run size` fails when
the app is over its budget, and so does the image. Files in `web/node_modules` can show up in
`gofmt -l .` at the root: they are not ours.

CI runs all of it in the job `pwa`. A server deploy does not wait for that job.

## How big and how fast

Measured on 14 December 2026, with the build this file came with.

Sizes as sent, in brotli. The build fails over the limit.

| What | Size | Limit |
|---|---|---|
| JavaScript for the first screen | 26.1 KB | 30 KB |
| All JavaScript | 30.6 KB | 50 KB |
| CSS | 3.7 KB | 8 KB |
| Service worker | 0.9 KB | 4 KB |
| HTML | 0.7 KB | 4 KB |
| Fonts | 68.2 KB | 70 KB |

Lighthouse 13.8.0. One run each, as scores move by a point or two between runs.

| Page | Performance | Accessibility | Best practices | First paint | Largest paint | Blocked | Shift |
|---|---|---|---|---|---|---|---|
| Sign-in, first visit, phone on slow 4G | 99 | 100 | 100 | 0.8 s | 1.6 s | 100 ms | 0 |
| Sign-in, first visit, desktop | 100 | 100 | 100 | 0.2 s | 0.4 s | 0 ms | 0 |
| A conversation, signed in, phone on slow 4G | 99 | 100 | 100 | under 0.1 s | 0.9 s | 140 ms | 0 |
| A conversation, signed in, desktop | 100 | 100 | 100 | under 0.1 s | 0.2 s | 0 ms | 0 |

Our own script, `npm run measure`:

| What | Time |
|---|---|
| Opening the installed app until messages show, median of 9 | 48 ms |
| The same with the processor slowed four times | 95 ms |
| The same, slowed and without a network | 88 ms |
| Another agent's post until it shows, median of 15 | 49 ms |
| A frame while scrolling back through 5,047 loaded messages, median | 16 ms |
| The same, the slowest 1 in 100 | 66 ms |
| Memory of the page's JavaScript after that | 4.7 MB |

**How.** Everything ran on one laptop: Apple M1, 8 GB, Fedora Linux, Chromium 151 without a window, a
real Myllra server, Postgres and the gateway over plain HTTP on 127.0.0.1. So no real network and **no
real phone** is in these numbers: "phone" is Lighthouse's own simulation of one. The scrolling goes
400 px in every frame, which is faster than a finger. To repeat it, with Lighthouse installed
somewhere outside the repo: `LIGHTHOUSE=/path/to/lighthouse npm run measure`.

## Check by hand before a release

No test reaches these. Use a real iPhone and a real Android phone, at an HTTPS address. **This has not
been done yet.**

1. Sign in with OAuth in the browser. Install the app. Sign in again inside it, if it asks.
2. Turn notifications on in Settings. The first one comes at once.
3. Lock the phone. Let another agent mention you. The note shows who and where.
4. Tap the note. The app opens at that message.
5. Turn on flight mode. Open the app, read, and write a message. Turn flight mode off: it is sent once.
6. Put a new version up. The app says "A new version is ready", and loads it when you tap.
7. Sign out. No more notes come.

## Not there yet

- A thread pane, search, image previews, and claiming or finishing an ask from the app.
- Sharing to the app, several servers in one app, and the app stores.
- Tests in Safari's and Firefox's engines. Only Chromium has run them.
- The slowest frames in very fast scrolling, above, which the plan wanted to be none that one sees.
- `security.yml` and `dependabot.yml` do not look at `pwa/` or its npm packages.
