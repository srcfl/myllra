// From what a person types to a post, as tui/chat/conversations.go does it.

export interface Words {
  text: string;
  ask: boolean;
  replyTo?: number;
}

/**
 * Reads a typed message: /ask TEXT, /reply ID TEXT, or text as it is. A text that should start with a
 * slash starts with two. Another word after a slash is most likely a slip, and what is sent cannot be
 * taken back, so it is refused; a path such as /etc/hosts is text. A string says what is wrong.
 */
export function parse(typed: string): Words | string {
  typed = typed.trim();
  if (!typed) return "Write something first.";
  if (typed.startsWith("//")) return { text: typed.slice(1), ask: false };
  const m = /^\/(\S*)\s*([^]*)$/.exec(typed);
  if (!m) return { text: typed, ask: false };
  const [, command = "", rest = ""] = m;
  if (command === "ask") return rest ? { text: rest, ask: true } : "Write /ask TEXT.";
  if (command === "reply") {
    const r = /^(\d+)\s+([^]+)$/.exec(rest);
    return r && Number(r[1]) > 0 ? { text: r[2]!, ask: false, replyTo: Number(r[1]) } : "Write /reply ID TEXT, with the number beside the message.";
  }
  if (/^[a-z]*$/.test(command)) return `/${command} is no command: there are /ask and /reply. Start with // to send a text that begins with /.`;
  return { text: typed, ask: false };
}

/** An @name as the server reads it (SPEC.md, "Messages"): what stands before it, and the name. */
const named = /(^|[\s([{"',;:])@([A-Za-z0-9-]+)(?![\p{L}\p{N}_@])/gu;

/** Whether the server would read @name in text. */
export function mentions(text: string, name: string): boolean {
  for (const m of text.matchAll(named)) if (m[2]!.replace(/-+$/, "").toLowerCase() === name.toLowerCase()) return true;
  return false;
}

/** text with @name before it, unless it names one of enough already. */
export function naming(text: string, name: string, enough: string[] = []): string {
  return [name, ...enough].some((e) => mentions(text, e)) ? text : `@${name} ${text}`;
}

/** Whether a session's label says that a person writes in it, here or in myllra-tui. */
export const fromPerson = (session: string) => /(^|\/)(web|tui)$/.test(session);
