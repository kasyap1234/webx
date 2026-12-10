import { test, beforeEach, afterEach } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { WebX, WebXError } from "../src/index.js";
import { parseRetryAfter, backoffMs } from "../src/transport.js";

let server, base, handler, hits;

beforeEach(async () => {
  hits = [];
  handler = (_req, res) => { res.writeHead(404); res.end(); };
  server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      hits.push({ method: req.method, url: req.url, headers: req.headers, body });
      handler(req, res, body);
    });
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  base = `http://127.0.0.1:${server.address().port}`;
});
afterEach(() => new Promise((r) => { server.closeAllConnections(); server.close(r); }));

const json = (res, status, obj, headers = {}) => {
  res.writeHead(status, { "content-type": "application/json", ...headers });
  res.end(JSON.stringify(obj));
};
const fast = { retryBaseMs: 1, retryMaxMs: 5 };

test("scrape sends bearer + snake_case body", async () => {
  handler = (_q, res) => json(res, 200, { success: true });
  const wx = new WebX({ baseUrl: base, apiKey: "k1" });
  await wx.scrape("https://e.com", { waitFor: ".x", maxAge: 5 });
  assert.equal(hits[0].headers.authorization, "Bearer k1");
  assert.deepEqual(JSON.parse(hits[0].body), { url: "https://e.com", wait_for: ".x", max_age: 5 });
});

test("env defaults: WEBX_API_KEY and WEBX_API_URL (fallback WEBX_URL)", () => {
  const saved = { ...process.env };
  try {
    delete process.env.WEBX_API_URL;
    process.env.WEBX_URL = "http://a:1/";
    process.env.WEBX_API_KEY = "envkey";
    let wx = new WebX();
    assert.equal(wx.base, "http://a:1");
    assert.equal(wx.apiKey, "envkey");
    process.env.WEBX_API_URL = "http://b:2";
    wx = new WebX();
    assert.equal(wx.base, "http://b:2");
  } finally {
    process.env = saved;
  }
});

test("retries 503 honoring Retry-After, then succeeds", async () => {
  let n = 0;
  handler = (_q, res) => (++n < 3 ? json(res, 503, { error: "busy" }, { "retry-after": "0" }) : json(res, 200, { ok: 1 }));
  const wx = new WebX({ baseUrl: base, ...fast });
  assert.deepEqual(await wx.health(), { ok: 1 });
  assert.equal(hits.length, 3);
});

test("429 exhausts retries and surfaces typed error with code", async () => {
  handler = (_q, res) => json(res, 429, { error: "slow down", code: "quota_exceeded" });
  const wx = new WebX({ baseUrl: base, maxRetries: 1, ...fast });
  await assert.rejects(wx.health(), (e) => {
    assert.ok(e instanceof WebXError);
    assert.equal(e.status, 429);
    assert.equal(e.code, "quota_exceeded");
    return true;
  });
  assert.equal(hits.length, 2);
});

test("4xx is not retried; 402 keeps .payment", async () => {
  handler = (_q, res) => json(res, 402, { error: "pay", code: "payment_required", payment: { amount: "1" } });
  const wx = new WebX({ baseUrl: base, ...fast });
  await assert.rejects(wx.scrape("https://e.com"), (e) => {
    assert.equal(e.code, "payment_required");
    assert.deepEqual(e.payment, { amount: "1" });
    return true;
  });
  assert.equal(hits.length, 1);
});

test("POST retries reuse one Idempotency-Key", async () => {
  let n = 0;
  handler = (_q, res) => (++n < 2 ? json(res, 502, { error: "bad gw" }) : json(res, 200, { id: "j" }));
  const wx = new WebX({ baseUrl: base, ...fast });
  await wx.crawl("https://e.com", { wait: false });
  assert.equal(hits.length, 2);
  assert.ok(hits[0].headers["idempotency-key"]);
  assert.equal(hits[0].headers["idempotency-key"], hits[1].headers["idempotency-key"]);
});

test("timeout → WebXError code=timeout", async () => {
  handler = () => {}; // never answers
  const wx = new WebX({ baseUrl: base, timeout: 50, maxRetries: 0 });
  await assert.rejects(wx.health(), (e) => e instanceof WebXError && e.code === "timeout");
});

test("per-call AbortSignal cancels", async () => {
  handler = () => {};
  const wx = new WebX({ baseUrl: base, timeout: 0 });
  const ac = new AbortController();
  const p = wx.scrape("https://e.com", { signal: ac.signal });
  setTimeout(() => ac.abort(), 20);
  await assert.rejects(p, (e) => e.name === "AbortError");
});

test("read() returns text from /r/{url}; pagesMd encodes query", async () => {
  handler = (req, res) => { res.writeHead(200, { "content-type": "text/markdown" }); res.end("# hi\n"); };
  const wx = new WebX({ baseUrl: base });
  assert.equal(await wx.read("https://example.com/a?b=1", { headers: { "X-Render": "1" } }), "# hi\n");
  assert.equal(hits[0].url, "/r/https://example.com/a?b=1");
  assert.equal(hits[0].headers["x-render"], "1");
  await wx.pagesMd("https://example.com/a b");
  assert.equal(hits[1].url, "/pages/md?url=https%3A%2F%2Fexample.com%2Fa%20b");
});

test("crawlEvents yields SSE frames until the stream ends", async () => {
  handler = (_q, res) => {
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write('data: {"id":"j","status":"running","completed":1,"total":3}\n\n');
    setTimeout(() => res.end('data: {"id":"j","status":"done","completed":3,"total":3}\r\n\r\n'), 10);
  };
  const wx = new WebX({ baseUrl: base });
  const seen = [];
  for await (const ev of wx.crawlEvents("j")) seen.push(ev.status);
  assert.deepEqual(seen, ["running", "done"]);
  assert.equal(hits[0].url, "/crawl/j/events");
});

test("crawlEvents throws on error event", async () => {
  handler = (_q, res) => {
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.end('event: error\ndata: {"error":"nope"}\n\n');
  };
  const wx = new WebX({ baseUrl: base });
  await assert.rejects(async () => { for await (const _ of wx.crawlEvents("x")); }, /nope/);
});

test("crawl polls job to completion", async () => {
  let polls = 0;
  handler = (req, res) => {
    if (req.method === "POST") return json(res, 200, { id: "j1" });
    return json(res, 200, { status: ++polls < 2 ? "running" : "done", data: [{ url: "u" }] });
  };
  const wx = new WebX({ baseUrl: base });
  const job = await (await wx.crawl("https://e.com", { wait: false })).poll({ interval: 5 });
  assert.equal(job.status, "done");
  assert.deepEqual(job.data, [{ url: "u" }]);
});

test("helpers: parseRetryAfter and backoffMs", () => {
  assert.equal(parseRetryAfter("2"), 2000);
  assert.equal(parseRetryAfter(null), null);
  assert.equal(parseRetryAfter(new Date(10_000).toUTCString(), 4_000), 6000);
  for (const bad of ["soon", "", "   ", "NaN", "Infinity", "12abc", "1.2.3"]) {
    assert.equal(parseRetryAfter(bad), null, bad);
  }
  assert.equal(parseRetryAfter(" 3 "), 3000);
  assert.equal(parseRetryAfter("-3"), 0);
  // A zone-less date is UTC, whatever the local zone.
  assert.equal(parseRetryAfter("Thu, 01 Jan 1970 00:00:10", 4_000), 6000);
  assert.equal(backoffMs(3, { base: 100, cap: 500 }, () => 1), 500);
  assert.equal(backoffMs(0, { base: 100, cap: 500 }, () => 0.5), 50);
});
