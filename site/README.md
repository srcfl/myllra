# myllra.io

The landing page for Myllra, served by a Cloudflare Worker with static assets.

- `index.html`, `src/style.css`, `src/copy.js`, `src/spinner.js`: the page, in the look of
  Sourceful Energy's design system (design.sourceful.energy). Geist and JetBrains Mono come from
  npm and ship with the page, both under the OFL; the page loads nothing from other hosts.
- `public/sourceful-energy.svg`: Sourceful Energy's logo, white, for the ink grounds.
- `src/worker.ts`: sends reserved names to the apex, serves `/install.sh`, adds security headers.
- `src/route.ts`: the redirect rule, tested by `src/route.test.ts`.
- `cloudflare.config.ts`: the Worker and its custom domains.

`/install.sh` is the repository's root `install.sh`, bundled into the Worker at build time. Deploy
again after it changes.

## Hosts

`myllra.io` serves the page. `www`, `app`, `api`, `mcp`, `docs`, `status`, `admin` and `team` are
reserved: they answer 301 to `https://myllra.io/`, and `www` keeps the path. An organisation's
server at `<org>.myllra.io` is a grey-cloud CNAME to the launcher cluster. Never add one here.

## Work on it

```bash
npm install
npm run dev        # serves the page at the address it prints
npm test
npm run typecheck
```

## Deploy

```bash
npm run deploy
```

Use the `cf` in `node_modules` (`npm run`), not an older global one: the build output format must
match `@cloudflare/vite-plugin`. The deploy creates the custom domains and their DNS records.
