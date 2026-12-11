import { WebXError, errorFromResponse } from "./errors.js";

const RETRY_STATUS = new Set([429, 500, 502, 503, 504]);
const MAX_RETRY_AFTER_MS = 60_000;

/** Retry-After → ms (delta-seconds or HTTP-date), or null if absent or malformed. */
export function parseRetryAfter(value, now = Date.now()) {
  if (typeof value !== "string") return null;
  const v = value.trim();
  if (!v) return null;
  if (/^[+-]?(\d+\.?\d*|\.\d+)$/.test(v)) return Math.max(0, Number(v) * 1000);
  if (!/[A-Za-z]{3}/.test(v)) return null; // HTTP dates always name the month
  // HTTP dates are GMT; read a zone-less date as UTC, not local time.
  const zoned = /(?:GMT|UTC|Z|[+-]\d{2}:?\d{2})$/i.test(v);
  const at = Date.parse(zoned ? v : `${v} UTC`);
  return Number.isNaN(at) ? null : Math.max(0, at - now);
}

/** Full-jitter exponential backoff: random in [0, min(cap, base·2^attempt)]. */
export function backoffMs(attempt, { base, cap }, rand = Math.random) {
  return rand() * Math.min(cap, base * 2 ** attempt);
}

function sleep(ms, signal) {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const t = setTimeout(() => { signal?.removeEventListener("abort", onAbort); resolve(); }, ms);
    const onAbort = () => { clearTimeout(t); reject(signal.reason); };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/**
 * Per-attempt signal = caller's signal + timeout. Returns {signal, done(),
 * timedOut()} — call done() to clear the timer.
 */
function attemptSignal(userSignal, timeoutMs) {
  const ctrl = new AbortController();
  let timedOut = false;
  const timer = timeoutMs > 0
    ? setTimeout(() => { timedOut = true; ctrl.abort(); }, timeoutMs)
    : null;
  const onUser = () => ctrl.abort(userSignal.reason);
  if (userSignal) {
    if (userSignal.aborted) ctrl.abort(userSignal.reason);
    else userSignal.addEventListener("abort", onUser, { once: true });
  }
  return {
    signal: ctrl.signal,
    timedOut: () => timedOut,
    done() {
      if (timer) clearTimeout(timer);
      userSignal?.removeEventListener("abort", onUser);
    },
  };
}

/**
 * fetch with timeout, caller cancellation and bounded retries on 429/5xx and
 * network failures. Returns the Response of the final attempt (2xx), or
 * throws WebXError. `stream: true` skips the timeout (SSE) and returns the
 * raw Response with its body unread.
 */
export async function request(cfg, method, path, { body, headers = {}, signal, stream = false } = {}) {
  const h = { ...headers };
  if (cfg.apiKey) h.Authorization = `Bearer ${cfg.apiKey}`;
  let payload;
  if (body !== undefined) {
    h["Content-Type"] = "application/json";
    payload = JSON.stringify(body);
    // One key per logical call, reused across retries → server can dedupe jobs.
    if (method === "POST") h["Idempotency-Key"] = globalThis.crypto.randomUUID();
  }

  for (let attempt = 0; ; attempt++) {
    const att = attemptSignal(signal, stream ? 0 : cfg.timeout);
    let delay = null;
    let failure;
    try {
      const resp = await fetch(cfg.base + path, { method, headers: h, body: payload, signal: att.signal });
      if (resp.ok) {
        // Timer stays armed only until headers arrive for streams; for buffered
        // reads the caller reads the body via readBody() before done().
        return { resp, finish: att.done, timedOut: att.timedOut, timeout: cfg.timeout, signal };
      }
      const text = await resp.text();
      att.done();
      failure = errorFromResponse(resp.status, resp.statusText, text);
      if (RETRY_STATUS.has(resp.status)) delay = parseRetryAfter(resp.headers.get("retry-after"));
      else throw failure;
    } catch (err) {
      att.done();
      if (err === failure) {
        throw err; // non-retryable HTTP status
      } else if (signal?.aborted) {
        throw signal.reason;
      } else if (att.timedOut()) {
        failure = new WebXError(`request timed out after ${cfg.timeout}ms`, 0, "timeout");
      } else {
        failure = new WebXError(`connection failed: ${err.cause?.code || err.message}`, 0, "connection");
      }
    }
    if (attempt >= cfg.maxRetries) throw failure;
    const wait = delay !== null
      ? Math.min(delay, MAX_RETRY_AFTER_MS)
      : backoffMs(attempt, { base: cfg.retryBaseMs, cap: cfg.retryMaxMs });
    await sleep(wait, signal);
  }
}

/** Read a successful response fully; releases the attempt timer. */
export async function readBody({ resp, finish, timedOut, timeout, signal }) {
  try {
    const text = await resp.text();
    try { return JSON.parse(text); } catch { return text; }
  } catch (err) {
    if (signal?.aborted) throw signal.reason;
    if (timedOut()) throw new WebXError(`request timed out after ${timeout}ms`, 0, "timeout");
    throw err;
  } finally {
    finish();
  }
}
