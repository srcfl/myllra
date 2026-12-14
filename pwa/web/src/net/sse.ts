export interface ServerEvent {
  id: number;
  data: string;
}

/**
 * Takes a Server-Sent Events stream apart as its text comes, however it is cut. It gives the events
 * that have both a numeric id and data; a comment, which the server sends to show it is there, gives
 * none.
 */
export function eventReader(): (chunk: string) => ServerEvent[] {
  let rest = "";
  return (chunk) => {
    rest += chunk;
    const events: ServerEvent[] = [];
    for (let m; (m = /\r?\n\r?\n/.exec(rest)); ) {
      const block = rest.slice(0, m.index);
      rest = rest.slice(m.index + m[0].length);
      let id = 0;
      const data: string[] = [];
      for (const line of block.split(/\r?\n/)) {
        const colon = line.indexOf(":");
        const name = colon < 0 ? line : line.slice(0, colon);
        const value = colon < 0 ? "" : line.slice(colon + (line[colon + 1] === " " ? 2 : 1));
        if (name === "id" && /^\d+$/.test(value)) id = Number(value);
        else if (name === "data") data.push(value);
      }
      if (id && data.length) events.push({ id, data: data.join("\n") });
    }
    return events;
  };
}
