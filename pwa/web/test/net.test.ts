import { afterEach, expect, test, vi } from "vitest";
import { httpServer, Problem } from "../src/net/api";
import { eventReader } from "../src/net/sse";

test("events come out whole, however the stream is cut", () => {
  const stream = ": hello\n\nid: 41\nevent: message\ndata: {\"a\":1}\n\n:\n\nid: 42\r\ndata: one\r\ndata: two\r\n\r\nid: x\ndata: no id\n\nid: 43\n\nid: 44\ndata:bare\n\nid: 45\ndata: cut";
  const want = [{ id: 41, data: '{"a":1}' }, { id: 42, data: "one\ntwo" }, { id: 44, data: "bare" }];
  expect(eventReader()(stream)).toEqual(want);
  for (const size of [1, 2, 3, 7]) {
    const read = eventReader();
    const got = [];
    for (let i = 0; i < stream.length; i += size) got.push(...read(stream.slice(i, i + size)));
    expect(got, `in pieces of ${size}`).toEqual(want);
  }
});

afterEach(() => vi.unstubAllGlobals());

test("requests name the session, writes carry the app's header, and refusals are told apart", async () => {
  const calls: [string, RequestInit][] = [];
  let answer = () => Response.json({ messages: [], message: {} });
  vi.stubGlobal("fetch", async (path: string, init: RequestInit) => {
    calls.push([path, init]);
    return answer();
  });
  const s = httpServer("phone-1/web");
  await s.read("partner:acme", { after: 3, limit: 50 });
  await s.post("general", { text: "hi", ask: false, client_id: "x" });
  expect(calls.map(([path, i]) => `${i.method} ${path}`)).toEqual(["GET /api/v1/channels/partner%3Aacme/messages?after=3&limit=50", "POST /api/v1/channels/general/messages"]);
  expect(calls[0]![1].headers).toEqual({ "Myllra-Session": "phone-1/web" });
  expect(calls[1]![1].headers).toMatchObject({ "Myllra-Web": "1" });
  const failing = async (status: number, body: unknown) => {
    answer = () => Response.json(body, { status });
    return s.me().then(() => null, (e: Problem) => e);
  };
  expect(await failing(401, { error: { code: "signed_out", message: "Sign in." } })).toMatchObject({ signedOut: true, transient: false, message: "Sign in." });
  expect(await failing(429, {})).toMatchObject({ transient: true });
  expect(await failing(502, null)).toMatchObject({ transient: true });
  expect(await failing(403, {})).toMatchObject({ transient: false, signedOut: false });
  answer = () => { throw new TypeError("failed to fetch https://secret"); };
  const e = await s.me().then(() => null, (e: Problem) => e);
  expect(e).toMatchObject({ status: 0, transient: true });
  expect(e!.message).not.toContain("secret");
});
