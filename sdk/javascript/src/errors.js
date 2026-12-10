export class WebXError extends Error {
  /** @param {string} message @param {number} status @param {string} code @param {object} [payment] */
  constructor(message, status = 0, code = "", payment = null) {
    super(message);
    this.name = "WebXError";
    this.status = status;
    this.code = code;       // payment_required | quota_exceeded | timeout | …
    this.payment = payment; // x402/AP2 metadata when code=payment_required
  }
}

/** Build a WebXError from a non-2xx response body (JSON {error, code, payment} or text). */
export function errorFromResponse(status, statusText, text) {
  let e = {};
  try { e = JSON.parse(text) || {}; } catch { /* plain-text body */ }
  return new WebXError(e.error || text || statusText, status, e.code || "", e.payment || null);
}
