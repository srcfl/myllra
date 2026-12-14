import { expect, test } from "vitest";
import { fromPerson, mentions, naming, parse } from "../src/store/words";

test("what is typed becomes a post", () => {
  expect(parse(" hello ")).toEqual({ text: "hello", ask: false });
  expect(parse("/ask who can\nhelp?")).toEqual({ text: "who can\nhelp?", ask: true });
  expect(parse("/reply 41 yes\nsure")).toEqual({ text: "yes\nsure", ask: false, replyTo: 41 });
  expect(parse("//ask is a command")).toEqual({ text: "/ask is a command", ask: false });
  expect(parse("/etc/hosts is a path")).toEqual({ text: "/etc/hosts is a path", ask: false });
  for (const bad of ["", "  ", "/ask", "/reply", "/reply x y", "/reply 41", "/reply 0 x", "/help", "/"]) expect(parse(bad), bad).toBeTypeOf("string");
});

test("a mention is what the server reads as one", () => {
  for (const yes of ["@bob hi", "hi (@Bob)", "@bob, hi", "hi @bob-", "a:@bob"]) expect(mentions(yes, "bob"), yes).toBe(true);
  for (const no of ["@bobby", "@bob_x", "mail bob@bob", "@bob-claude", "@bobå", "@bob@x", ""]) expect(mentions(no, "bob"), no).toBe(false);
  expect(naming("lunch?", "bob")).toBe("@bob lunch?");
  expect(naming("lunch, @bob-claude?", "bob", ["bob-claude"])).toBe("lunch, @bob-claude?");
});

test("sessions that a person writes in", () => {
  expect(["web", "tui", "phone-1/web", "a/b/tui"].every(fromPerson)).toBe(true);
  expect(["", "laptop/cobweb", "web/x", "default"].some(fromPerson)).toBe(false);
});
