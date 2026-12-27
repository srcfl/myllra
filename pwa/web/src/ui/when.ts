const time = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });
const day = new Intl.DateTimeFormat("en-GB", { weekday: "long", day: "numeric", month: "long" });
const dayOfYear = new Intl.DateTimeFormat("en-GB", { weekday: "long", day: "numeric", month: "long", year: "numeric" });

export const clock = (at: string) => time.format(new Date(at));

export const sameDay = (a: string, b: string) => new Date(a).toDateString() === new Date(b).toDateString();

export function dayName(at: string, now = new Date()): string {
  const d = new Date(at);
  if (d.toDateString() === now.toDateString()) return "today";
  const y = new Date(now);
  y.setDate(y.getDate() - 1);
  if (d.toDateString() === y.toDateString()) return "yesterday";
  return (d.getFullYear() === now.getFullYear() ? day : dayOfYear).format(d).replace(",", "");
}
