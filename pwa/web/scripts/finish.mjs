// After vite build: tells the service worker which files to keep, and puts compressed copies beside
// the files, so that the gateway compresses nothing while it serves.
import { createHash } from "node:crypto";
import { readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";

const root = "dist/app";
const list = () =>
  readdirSync(root, { recursive: true, withFileTypes: true })
    .filter((f) => f.isFile())
    .map((f) => `${f.parentPath}/${f.name}`.slice(root.length))
    .sort();

// What the app needs without a network. The rest (other icons, licences) comes when it is asked for.
const kept = list().filter((f) => /^\/(index\.html|manifest\.webmanifest|icon\.svg|icon-192\.png|badge\.png|fonts\/.*\.woff2|assets\/.*)$/.test(f));
const hash = createHash("sha256");
for (const f of kept) hash.update(f).update(readFileSync(root + f));

const worker = readFileSync(`${root}/sw.js`, "utf8");
const done = worker.replace('["__FILES__"]', JSON.stringify(kept)).replace("__VERSION__", hash.digest("hex").slice(0, 12));
if (done.includes("__FILES__") || done.includes("__VERSION__") || /\bimport\b/.test(done)) throw new Error("sw.js is not as finish.mjs expects it");
writeFileSync(`${root}/sw.js`, done);

for (const f of list().filter((f) => /\.(html|js|css|svg|webmanifest|txt)$/.test(f))) {
  const raw = readFileSync(root + f);
  writeFileSync(`${root}${f}.br`, brotliCompressSync(raw, { params: { [constants.BROTLI_PARAM_QUALITY]: 11, [constants.BROTLI_PARAM_SIZE_HINT]: raw.length } }));
  writeFileSync(`${root}${f}.gz`, gzipSync(raw, { level: 9 }));
}
