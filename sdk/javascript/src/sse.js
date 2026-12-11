import { WebXError } from "./errors.js";

/**
 * Parse an SSE byte stream into {event, data} frames. Handles chunk
 * boundaries anywhere, CRLF, comments and multi-line data.
 * @param {ReadableStream<Uint8Array>} body
 */
export async function* sseFrames(body) {
  const reader = body.getReader();
  const dec = new TextDecoder();
  let buf = "";
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (value) buf += dec.decode(value, { stream: !done });
      buf = buf.replace(/\r\n?/g, "\n");
      let i;
      while ((i = buf.indexOf("\n\n")) >= 0) {
        const frame = parseFrame(buf.slice(0, i));
        buf = buf.slice(i + 2);
        if (frame) yield frame;
      }
      if (done) break;
    }
    const tail = parseFrame(buf);
    if (tail) yield tail;
  } finally {
    reader.cancel().catch(() => {});
  }
}

function parseFrame(raw) {
  let event = "message";
  const data = [];
  for (const line of raw.split("\n")) {
    if (!line || line.startsWith(":")) continue;
    const c = line.indexOf(":");
    const field = c < 0 ? line : line.slice(0, c);
    const val = c < 0 ? "" : line.slice(c + 1).replace(/^ /, "");
    if (field === "event") event = val;
    else if (field === "data") data.push(val);
  }
  return data.length ? { event, data: data.join("\n") } : null;
}

/** Yield parsed JSON payloads; an `error` event throws WebXError. */
export async function* jsonEvents(body) {
  for await (const { event, data } of sseFrames(body)) {
    let payload;
    try { payload = JSON.parse(data); } catch { payload = data; }
    if (event === "error") throw new WebXError(payload?.error || String(data));
    yield payload;
  }
}
