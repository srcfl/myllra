// Draws the icons from the mark in public/icon.svg, with the Chromium that Playwright brings. The
// results are committed: run it again only when the mark changes.
import { readFileSync } from "node:fs";
import { chromium } from "@playwright/test";

const svg = readFileSync("public/icon.svg", "utf8");
const inner = svg.replace(/<\/?svg[^>]*>/g, "");
const mark = inner.replace(/<rect[^>]*>/g, "");
const wrap = (body, box = "0 0 64 64") => `<svg xmlns="http://www.w3.org/2000/svg" viewBox="${box}" fill="none" width="100%" height="100%">${body}</svg>`;

const icons = {
  "icon-192.png": [192, wrap(inner)],
  "icon-512.png": [512, wrap(inner)],
  // Apple rounds the corners itself, and shows no transparency.
  "icon-180.png": [180, wrap(`<rect width="64" height="64" fill="#0a0a0a"/>${mark}`)],
  // Android may cut away everything outside a circle of 80 %.
  "icon-maskable.png": [512, wrap(`<rect x="-12" y="-12" width="88" height="88" fill="#0a0a0a"/>${mark}`, "-12 -12 88 88")],
  // Android's status bar uses only the shape, in white.
  "badge.png": [96, wrap(mark.replace(/#[0-9a-f]{6}/g, "#fff"), "4 4 56 56")],
};

const browser = await chromium.launch({ executablePath: process.env.CHROMIUM || undefined });
for (const [name, [size, body]] of Object.entries(icons)) {
  const page = await browser.newPage({ viewport: { width: size, height: size } });
  await page.setContent(`<style>html,body{margin:0;height:100%;background:transparent}svg{display:block}</style>${body}`);
  await page.screenshot({ path: `public/${name}`, omitBackground: true });
  await page.close();
}
await browser.close();
