import { expect, test } from "vitest";
import { far, heightFrom, windowAt } from "../src/ui/window";

const rows = (h: number) => () => h;

test("at the end: the screen, and some above it", () => {
  expect(windowAt(1000, rows(40), 0, 800)).toEqual([1000 - (800 + far) / 40, 1000]);
});

test("a short list is in the page whole, and an empty one is nothing", () => {
  expect(windowAt(10, rows(40), 0, 800)).toEqual([0, 10]);
  expect(windowAt(0, rows(40), 0, 800)).toEqual([0, 0]);
});

test("far up, the rows below go, and as much stays on both sides", () => {
  const up = 20_000;
  const [from, to] = windowAt(1000, rows(40), up, 800);
  expect(heightFrom(to, 1000, rows(40))).toBe(up - far);
  expect(heightFrom(from, 1000, rows(40))).toBe(up + 800 + far);
});

test("rows of any height: the screen is always covered", () => {
  const h = (i: number) => (i % 7 === 0 ? undefined : 20 + ((i * 37) % 900));
  const all = heightFrom(0, 500, h);
  for (let up = -300; up < all; up += 331) {
    const [from, to] = windowAt(500, h, up, 900);
    expect(heightFrom(to, 500, h)).toBeLessThanOrEqual(Math.max(0, up - far));
    if (from > 0) expect(heightFrom(from, 500, h)).toBeGreaterThanOrEqual(up + 900 + far);
    expect(to).toBeGreaterThan(from);
  }
});
