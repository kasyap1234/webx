/**
 * webx — JavaScript SDK for the webx web toolkit.
 * Zero dependencies — uses global fetch (Node 18+).
 *
 *   import { WebX } from "webx-sdk";
 *   const wx = new WebX({ baseUrl: "http://localhost:8080" });
 *   const doc = await wx.scrape("https://example.com");
 *   console.log(doc.data.markdown);
 *
 * Env fallbacks: WEBX_API_KEY, WEBX_API_URL (or WEBX_URL).
 * Every method accepts `{signal}` to cancel that call.
 */

import { WebXError } from "./errors.js";
import { request, readBody } from "./transport.js";
import { jsonEvents } from "./sse.js";

export { WebXError };

const env = (k) => (typeof process !== "undefined" ? process.env?.[k] : undefined) || undefined;
const TERMINAL = new Set(["done", "failed", "cancelled"]);

/** camelCase option keys → the API's snake_case. */
function snake(obj) {
  const out = {};
  for (const [k, v] of Object.entries(obj)) {
    if (v === undefined) continue;
    out[k.replace(/[A-Z]/g, c => "_" + c.toLowerCase())] = v;
  }
  return out;
}

const sleep = (ms, signal) => new Promise((resolve, reject) => {
  if (signal?.aborted) return reject(signal.reason);
  const t = setTimeout(resolve, ms);
  signal?.addEventListener("abort", () => { clearTimeout(t); reject(signal.reason); }, { once: true });
});

export class Job {
  /** @param {WebX} client @param {string} id */
  constructor(client, id) {
    this.client = client;
    this.id = id;
    this.status = "queued";
    this.data = [];
  }

  /**
   * Poll until done/failed/cancelled.
   * @param {{interval?: number, timeout?: number, signal?: AbortSignal,
   *          onTick?: (status: string, done: number, total: number) => void}} [opts]
   */
  async poll(opts = {}) {
    const { interval = 1500, timeout = 600000, signal, onTick } = opts;
    const deadline = Date.now() + timeout;
    while (Date.now() < deadline) {
      const st = await this.client._get(`/crawl/${this.id}`, { signal });
      this.status = st.status || "?";
      this.data = st.data || [];
      this.result = st.result; // research/extract/agent payloads
      onTick?.(this.status, st.completed ?? 0, st.total ?? 0);
      if (TERMINAL.has(this.status)) {
        if (this.status === "failed") throw new WebXError(`job failed: ${st.error || ""}`);
        return this;
      }
      await sleep(interval, signal);
    }
    throw new WebXError(`job ${this.id} timed out`, 0, "timeout");
  }

  /** Live progress events — see WebX#crawlEvents. */
  events(opts) { return this.client.crawlEvents(this.id, opts); }

  /** Pages that failed fetch → {errors: [{url, error, status}]}. */
  errors(opts) { return this.client._get(`/crawl/${this.id}/errors`, opts); }

  cancel(opts) { return this.client._post(`/crawl/${this.id}/cancel`, {}, opts); }
}

export class WebX {
  /**
   * @param {{baseUrl?: string, apiKey?: string, timeout?: number,
   *          maxRetries?: number, retryBaseMs?: number, retryMaxMs?: number}} [opts]
   * apiKey — a webx_… key from POST /keys, or the deployment's WEBX_API_KEY
   *   (default: env WEBX_API_KEY).
   * baseUrl — default env WEBX_API_URL, then WEBX_URL, then http://localhost:8080.
   * timeout — per-attempt ms (default 120000; 0 disables).
   * maxRetries — extra attempts on 429/5xx/network errors (default 2), with
   *   jittered exponential backoff; Retry-After is honored.
   */
  constructor({
    baseUrl = env("WEBX_API_URL") || env("WEBX_URL") || "http://localhost:8080",
    apiKey = env("WEBX_API_KEY") || null,
    timeout = 120000,
    maxRetries = 2,
    retryBaseMs = 500,
    retryMaxMs = 8000,
  } = {}) {
    this.base = baseUrl.replace(/\/+$/, "");
    this.apiKey = apiKey;
    this.timeout = timeout;
    this.maxRetries = maxRetries;
    this.retryBaseMs = retryBaseMs;
    this.retryMaxMs = retryMaxMs;
  }

  /** @param {"GET"|"POST"|"PATCH"|"DELETE"} method @param {{body?: any, signal?: AbortSignal}} [o] */
  async _req(method, path, o = {}) {
    return readBody(await request(this, method, path, o));
  }

  _post(path, body, o) { return this._req("POST", path, { ...o, body }); }
  _get(path, o) { return this._req("GET", path, o); }
  _patch(path, body, o) { return this._req("PATCH", path, { ...o, body }); }
  _delete(path, o) { return this._req("DELETE", path, o); }

  /** POST {…base, …snake(opts)}; `signal` in opts cancels the call instead of going in the body. */
  _call(path, base, opts = {}) {
    const { signal, ...rest } = opts;
    return this._post(path, { ...base, ...snake(rest) }, { signal });
  }

  // ── core API ───────────────────────────────────────────────────────────

  /**
   * Fetch a page → {success, data:{markdown,title,...}}.
   * @param {string} url
   * @param {object} [opts] — formats, render, actions, waitFor→wait_for,
   *   session, pageSession→page_session, engine:"light", cookies, maxAge→max_age,
   *   zdr… camelCase is converted to the API's snake_case.
   */
  scrape(url, opts) { return this._call("/scrape", { url }, opts); }

  /** @param {string} query */
  search(query, opts) { return this._call("/search", { query }, opts); }

  /**
   * Grounded answer — Exa's /answer. Returns {success, answer|null,
   * answer_type, evidence_md, citations[]}. answer_type is "llm" only
   * when a WEBX_LLM_* backend actually synthesized; otherwise extractive.
   */
  answer(query, opts) { return this._call("/answer", { query }, opts); }

  /** Sitemap/URL discovery → {success, links[]}. */
  map(url, opts) { return this._call("/map", { url }, opts); }

  /**
   * Markdown for any page via the reader endpoint (GET /r/{url}) → string.
   * @param {string} url
   * @param {{headers?: Record<string,string>, signal?: AbortSignal}} [opts]
   *   headers: X-Engine, X-Render, X-Token-Budget, X-Target-Selector, …
   */
  async read(url, { headers, signal } = {}) {
    return readText(await request(this, "GET", `/r/${url}`, { headers, signal }));
  }

  /** Stored markdown snapshot of an indexed URL (GET /pages/md) → string. */
  async pagesMd(url, { signal } = {}) {
    return readText(await request(this, "GET", `/pages/md?url=${encodeURIComponent(url)}`, { signal }));
  }

  /**
   * Live job progress over SSE → async iterator of
   * {id, status, kind, completed, total, has_pages, error}. Ends when the job
   * reaches a terminal state. Break out of the loop or abort `signal` to stop.
   *
   *   for await (const ev of wx.crawlEvents(job.id)) console.log(ev.completed, ev.total);
   */
  async *crawlEvents(jobId, { signal } = {}) {
    const r = await request(this, "GET", `/crawl/${jobId}/events`,
      { headers: { Accept: "text/event-stream" }, signal, stream: true });
    try {
      yield* jsonEvents(r.resp.body);
    } finally {
      r.finish();
    }
  }

  /**
   * Structured extraction — {css:{field:selector}} is deterministic (zero LLM).
   * url may be a wildcard "example.com/*" (requires async:true); urls[] batches.
   * async:true (or wait:false) returns a Job — job.result holds the payload.
   */
  async extract(url, opts = {}) {
    return this._maybeJob("/extract", { url }, opts, true);
  }

  /**
   * Deep research → cited report. outputSchema → JSON output.
   * async:true / wait:false returns a Job — job.result holds the report.
   */
  async research(question, opts = {}) {
    return this._maybeJob("/research", { query: question }, opts, true);
  }

  /**
   * Goal-only extraction — find the pages, extract what's asked
   * (Firecrawl /agent parity). wait:true (default) → result;
   * wait:false → Job handle (job.result holds the extraction).
   * @param {string} goal
   * @param {{url?: string, schema?: object, limit?: number, render?: boolean,
   *          webhookUrl?: string, webhookSecret?: string, wait?: boolean}} [opts]
   */
  async agent(goal, opts = {}) {
    return this._maybeJob("/agent", { goal }, opts, false);
  }

  /**
   * Shared sync-or-job flow: wait:false → Job handle; async:true with wait
   * (default) → polled Job when `pollWhenAsync`, else the raw response.
   */
  async _maybeJob(path, base, opts, pollWhenAsync) {
    const { wait = true, signal, ...rest } = opts;
    const body = { ...base, ...snake(rest) };
    if (!wait) body.async = true;
    const res = await this._post(path, body, { signal });
    if (body.async && res.id && (!wait || pollWhenAsync)) {
      const job = new Job(this, res.id);
      return wait ? job.poll({ signal }) : job;
    }
    return res;
  }

  /** Fact-check → {verdict, confidence, sources}. */
  verify(claim, opts) { return this._call("/verify", { claim }, opts); }

  similar(url, opts) { return this._call("/similar", { url }, opts); }

  /** Wayback: {at:"2020"} fetches the nearest capture, else lists snapshots. */
  wayback(url, opts) { return this._call("/wayback", { url }, opts); }

  /**
   * Async crawl → Job handle. Set wait:false to skip polling.
   * @param {string} url
   * @param {{goal?: string, limit?: number, depth?: number, semantic?: boolean,
   *          webhookUrl?: string, wait?: boolean}} [opts]
   */
  async crawl(url, opts = {}) {
    const { wait = true, ...rest } = opts;
    const res = await this._call("/crawl", { url }, rest);
    const job = new Job(this, res.id);
    return wait ? job.poll({ signal: opts.signal }) : job;
  }

  async batchScrape(urls, options = {}, { wait = true, signal } = {}) {
    const res = await this._post("/batch/scrape", { urls, options }, { signal });
    const job = new Job(this, res.id);
    return wait ? job.poll({ signal }) : job;
  }

  // ── tenancy (admin key required) ────────────────────────────────────────

  /** Create an API key → {key} shown once. */
  createKey(name, opts) { return this._call("/keys", { name }, opts); }
  keys(o) { return this._get("/keys", o); }
  updateKey(id, fields) { return this._patch(`/keys/${id}`, snake(fields)); }
  deleteKey(id, o) { return this._delete(`/keys/${id}`, o); }

  /** Metering report — members see own key, admins all. */
  usage({ days = 30, key = "", signal } = {}) {
    return this._get(`/usage?days=${days}${key ? `&key=${encodeURIComponent(key)}` : ""}`, { signal });
  }

  /** Request audit trail — licensed deployments only. */
  audit(limit = 500, o) { return this._get(`/audit?limit=${limit}`, o); }

  /** Recurring job — cron "0 9 * * *", action "crawl"|"batch". */
  schedule({ name, cron, action, params = {}, timezone = "", webhookUrl = "", signal }) {
    return this._post("/schedules", {
      name, cron, action, params, timezone, webhook_url: webhookUrl }, { signal });
  }
  schedules(o) { return this._get("/schedules", o); }
  updateSchedule(id, fields) { return this._patch(`/schedules/${id}`, snake(fields)); }
  deleteSchedule(id, o) { return this._delete(`/schedules/${id}`, o); }

  jobs(o) { return this._get("/jobs", o); }
  jobErrors(jobId, o) { return this._get(`/crawl/${jobId}/errors`, o); }
  cancel(jobId, o) { return this._post(`/crawl/${jobId}/cancel`, {}, o); }
  doctor(o) { return this._get("/doctor", o); }
  health(o) { return this._get("/health", o); }
  ready(o) { return this._get("/ready", o); }
  version(o) { return this._get("/version", o); }
}

/** Body of a successful response as text (reader/markdown endpoints). */
async function readText(r) {
  try {
    return await r.resp.text();
  } finally {
    r.finish();
  }
}
