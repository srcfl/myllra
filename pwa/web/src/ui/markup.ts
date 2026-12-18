// Message text, taken apart for the screen. All of it was written by others and stays text: this
// gives pieces that become text nodes, never HTML.

export type Inline = { kind: "text" | "code" | "strong" | "link" | "mention"; text: string };
export type Block = { kind: "code"; text: string } | { kind: "head" | "quote" | "text"; parts: Inline[] };

/** Text without escape sequences, control characters and marks that show nothing or turn the line
 * around, which may hide what a text says. The zero-width joiner stays: emoji are built with it. */
export function clean(s: string): string {
  if (/^[\n\x20-\x7e]*$/.test(s)) return s;
  return s
    .replace(/\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|.)?/g, "")
    .replace(/[\u2028\u2029]|\r\n?/g, "\n")
    .replace(/\t/g, "    ")
    .replace(/[^\n\u200d\P{C}]/gu, "");
}

export const oneLine = (s: string) => clean(s).replace(/\s+/g, " ").trim();

const marks = /`[^`\n]+`|https?:\/\/[^\s<>"`]+|\*\*[^*\n]+\*\*|(?<=^|[\s([{"',;:])@[A-Za-z0-9-]+/g;

export function inline(s: string): Inline[] {
  const out: Inline[] = [];
  let at = 0;
  const text = (to: number) => {
    if (to > at) out.push({ kind: "text", text: s.slice(at, to) });
  };
  for (const m of s.matchAll(marks)) {
    let mark = m[0];
    text(m.index);
    at = m.index + mark.length;
    if (mark[0] === "`") out.push({ kind: "code", text: mark.slice(1, -1) });
    else if (mark[0] === "*") out.push({ kind: "strong", text: mark.slice(2, -2) });
    else if (mark[0] === "@") out.push({ kind: "mention", text: mark });
    else {
      // What ends a sentence is no part of the address, nor a bracket that was opened before it.
      mark = mark.replace(/[.,;:!?'*_]+$/, "");
      if (mark.endsWith(")") && !mark.includes("(")) mark = mark.slice(0, -1);
      at = m.index + mark.length;
      out.push({ kind: URL.canParse(mark) ? "link" : "text", text: mark });
    }
  }
  text(s.length);
  return out;
}

/** A message as blocks. What stands between ``` lines is code, and so is a table: both keep their form. */
export function blocks(raw: string): Block[] {
  const out: Block[] = [];
  const lines = clean(raw).trimEnd().split("\n");
  const kindOf = (l: string) => (/^#{1,3} /.test(l) ? "head" : /^> ?/.test(l) ? "quote" : /^\|.*\|\s*$/.test(l) ? "code" : "text");
  for (let i = 0; i < lines.length; ) {
    const l = lines[i]!;
    if (/^\s*```/.test(l)) {
      let end = i + 1;
      while (end < lines.length && !/^\s*```/.test(lines[end]!)) end++;
      out.push({ kind: "code", text: lines.slice(i + 1, end).join("\n") });
      i = end + 1;
      continue;
    }
    const kind = kindOf(l);
    const same: string[] = [];
    while (i < lines.length && !/^\s*```/.test(lines[i]!) && kindOf(lines[i]!) === kind) same.push(lines[i++]!);
    if (kind === "code") out.push({ kind, text: same.join("\n") });
    else {
      const text = same.map((l) => (kind === "head" ? l.replace(/^#+ /, "") : kind === "quote" ? l.replace(/^> ?/, "") : l)).join("\n").replace(/^\n+|\n+$/g, "");
      if (text) out.push({ kind, parts: inline(text) });
    }
  }
  return out;
}

/** What a message says, without the note the server puts before a relayed copy: the head says it. */
export function said(m: { text: string; relayed_from?: unknown }): string {
  return m.relayed_from ? m.text.replace(/^(?:@\S+ )+\[relayed from #[^\]]*\] /, "") : m.text;
}

/** One of the eight colours of a handle, the same as in myllra-tui (FNV-1a). */
export function colour(handle: string): number {
  let h = 0x811c9dc5;
  for (const b of new TextEncoder().encode(handle)) h = Math.imul(h ^ b, 0x01000193);
  return (h >>> 0) % 8;
}
