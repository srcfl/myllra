// The budgets. They are what the browser downloads, in brotli; a build over one of them fails. The
// first screen is what index.html asks for by itself: its script, and all that one imports at once.
import { readdirSync, readFileSync, statSync } from "node:fs";

const root = "dist/app";
const budgets = { "first screen's JS": 30, "all JS": 50, "CSS": 8, "service worker": 4, "HTML": 4, "fonts": 70 };

const br = (f) => statSync(`${root}/${f}.br`).size;
const assets = readdirSync(`${root}/assets`).filter((f) => !/\.(br|gz)$/.test(f));
const js = assets.filter((f) => f.endsWith(".js"));
const html = readFileSync(`${root}/index.html`, "utf8");

const first = new Set(js.filter((f) => html.includes(f)));
for (const f of first) {
  const code = readFileSync(`${root}/assets/${f}`, "utf8");
  for (const [, dep] of code.matchAll(/(?:from|import)\s*["'`]\.\/([^"'`]+)["'`]/g)) if (js.includes(dep)) first.add(dep);
}

const sum = (files) => files.reduce((n, f) => n + br(f), 0);
const sizes = {
  "first screen's JS": sum([...first].map((f) => `assets/${f}`)),
  "all JS": sum(js.map((f) => `assets/${f}`)),
  "CSS": sum(assets.filter((f) => f.endsWith(".css")).map((f) => `assets/${f}`)),
  "service worker": br("sw.js"),
  "HTML": br("index.html"),
  "fonts": readdirSync(`${root}/fonts`).filter((f) => f.endsWith(".woff2")).reduce((n, f) => n + statSync(`${root}/fonts/${f}`).size, 0),
};

let over = false;
for (const [name, limit] of Object.entries(budgets)) {
  const kb = sizes[name] / 1024;
  const bad = !first.size || kb > limit;
  over ||= bad;
  console.log(`${bad ? "OVER" : "ok  "}  ${name.padEnd(18)} ${kb.toFixed(1).padStart(6)} KB of ${limit}`);
}
for (const f of js) console.log(`      ${first.has(f) ? "first" : "later"}  ${f.padEnd(28)} ${(br(`assets/${f}`) / 1024).toFixed(1).padStart(6)} KB`);
process.exit(over ? 1 : 0);
