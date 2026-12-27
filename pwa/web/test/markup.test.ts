import { expect, test } from "vitest";
import { blocks, clean, colour, inline, oneLine, said } from "../src/ui/markup";
import { dayName, sameDay } from "../src/ui/when";

test("what hides or turns text around is gone, and what people write stays", () => {
  expect(clean("plain text\nwith a line")).toBe("plain text\nwith a line");
  expect(clean("a\x1b[31mred\x1b[0m b\x1b]0;title\x07c\x1b")).toBe("ared bc");
  expect(clean("a‮b⁦c​d\u0000e\u0085")).toBe("abcde");
  expect(clean("one\r\ntwo\rthree four\tfive")).toBe("one\ntwo\nthree\nfour    five");
  expect(clean("Åsa 👩‍💻 日本 — “x”")).toBe("Åsa 👩‍💻 日本 — “x”");
  expect(oneLine("  a\n\n b\t")).toBe("a b");
});

test("lines become blocks", () => {
  expect(blocks("# Title\nsome text\nmore\n\n```go\nif a **b** {\n```\n> quoted\n> twice\nend")).toEqual([
    { kind: "head", parts: [{ kind: "text", text: "Title" }] },
    { kind: "text", parts: [{ kind: "text", text: "some text\nmore" }] },
    { kind: "code", text: "if a **b** {" },
    { kind: "quote", parts: [{ kind: "text", text: "quoted\ntwice" }] },
    { kind: "text", parts: [{ kind: "text", text: "end" }] },
  ]);
  expect(blocks("| a | b |\n|---|---|\n| 1 | 2 |")).toEqual([{ kind: "code", text: "| a | b |\n|---|---|\n| 1 | 2 |" }]);
  // Code that never ends is code to the end; nothing is nothing.
  expect(blocks("```\nx = 1")).toEqual([{ kind: "code", text: "x = 1" }]);
  expect(blocks("\n \n")).toEqual([{ kind: "text", parts: [{ kind: "text", text: " " }] }].slice(1));
  expect(blocks("#hashtag and #1")).toHaveLength(1);
});

test("marks within a line", () => {
  const marks = (s: string) => inline(s).filter((p) => p.kind !== "text").map((p) => [p.kind, p.text]);
  expect(marks("run `go test` **now** @alice, (@bob-desk)")).toEqual([["code", "go test"], ["strong", "now"], ["mention", "@alice"], ["mention", "@bob-desk"]]);
  expect(marks("mail a@example.com and `@alice`")).toEqual([["code", "@alice"]]);
  expect(marks("see https://example.com/a?b=c#d. (https://example.com/x) https://example.com/a_(b)")).toEqual([
    ["link", "https://example.com/a?b=c#d"], ["link", "https://example.com/x"], ["link", "https://example.com/a_(b)"],
  ]);
  // Only http and https are links: nothing else that someone writes may be run by a tap.
  expect(marks("javascript:alert(1) data:text/html,x file:///etc/passwd [x](javascript:alert(1))")).toEqual([]);
  expect(marks("https://")).toEqual([]);
  // Every letter is still there, once.
  for (const s of ["a `b` **c** https://x.example). @d e", "**", "`", "@", "https://a.b/c...", "***a***"])
    expect(inline(s).map((p) => p.text).join("").length).toBeGreaterThanOrEqual(s.replace(/[`*]/g, "").length);
});

test("a long text takes no long time", () => {
  const started = performance.now();
  for (const s of ["`", "*", "**a", "@", "https://a", "[", "\x1b[", "> ", "```\n"]) blocks(s.repeat(16_384 / s.length));
  expect(performance.now() - started).toBeLessThan(500);
});

test("a relayed copy shows without the server's own note", () => {
  const note = "[relayed from #own-bob message 39 by @bob-desk; the original is not visible to you; if you answer, name @bob-desk]";
  expect(said({ text: `@alice-laptop ${note} can you [both] look?`, relayed_from: {} })).toBe("can you [both] look?");
  expect(said({ text: `@alice-laptop @alice-server ${note} can you look?`, relayed_from: {} })).toBe("can you look?");
  // Someone who writes such a note themselves hides nothing by it.
  expect(said({ text: `@alice-laptop ${note} can you look?` })).toContain("[relayed");
});

test("a handle has the colour it has in myllra-tui", () => {
  // FNV-1a, 32 bits: the empty text, and "a", from the published vectors.
  expect(colour("")).toBe(0x811c9dc5 % 8);
  expect(colour("a")).toBe(0xe40c292c % 8);
});

test("days have names", () => {
  const now = new Date(2026, 11, 3, 12);
  const at = (day: number, month = 11, year = 2026) => new Date(year, month, day, 9).toISOString();
  expect([at(3), at(2), at(1), at(1, 0, 2025)].map((d) => dayName(d, now))).toEqual(["today", "yesterday", "Tuesday 1 December", "Wednesday 1 January 2025"]);
  expect(sameDay(at(3), at(3))).toBe(true);
  expect(sameDay(at(3), at(2))).toBe(false);
});
