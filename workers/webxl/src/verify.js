// Webhook signature verification (Standard Webhooks for Polar, Stripe-Signature
// for Stripe). Web Crypto only — no dependencies.

const SIG_TOLERANCE_S = 300;
const te = new TextEncoder();

export const b64d = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0));
export const b64 = (b) => btoa(String.fromCharCode(...b));
const hex = (b) => [...b].map((x) => x.toString(16).padStart(2, "0")).join("");

// Length-independent constant-time compare for ASCII digests.
export const eq = (a, b) => {
	let r = a.length ^ b.length;
	for (let i = 0; i < Math.max(a.length, b.length); i++) {
		r |= (a.charCodeAt(i) || 0) ^ (b.charCodeAt(i) || 0);
	}
	return r === 0;
};

async function hmac(keyBytes, msg) {
	const key = await crypto.subtle.importKey(
		"raw", keyBytes, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
	return new Uint8Array(await crypto.subtle.sign("HMAC", key, te.encode(msg)));
}

const fresh = (tsSeconds, nowMs) =>
	Number.isFinite(tsSeconds) && tsSeconds > 0 &&
	Math.abs(nowMs / 1000 - tsSeconds) <= SIG_TOLERANCE_S;

// Standard Webhooks: HMAC-SHA256 base64 over "{id}.{ts}.{body}"; key is the
// whsec_-stripped base64-decoded secret; header "v1,<sig> [v1,<sig>...]".
export async function verifyPolar(env, headers, body, nowMs = Date.now()) {
	const secret = env.POLAR_WEBHOOK_SECRET;
	if (!secret) return false;
	const id = headers.get("webhook-id");
	const ts = parseInt(headers.get("webhook-timestamp") || "", 10);
	const sigHeader = headers.get("webhook-signature") || "";
	if (!id || !fresh(ts, nowMs)) return false;
	let key = te.encode(secret);
	if (secret.startsWith("whsec_")) {
		try { key = b64d(secret.slice(6)); } catch { /* raw secret */ }
	}
	const want = b64(await hmac(key, `${id}.${ts}.${body}`));
	return sigHeader.split(/\s+/).some((e) => {
		const i = e.indexOf(",");
		return i > 0 && e.slice(0, i) === "v1" && eq(e.slice(i + 1), want);
	});
}

// Stripe-Signature "t=…,v1=hex,…": HMAC-SHA256 hex over "{t}.{body}", raw secret.
export async function verifyStripe(env, header, body, nowMs = Date.now()) {
	const secret = env.STRIPE_WEBHOOK_SECRET;
	if (!secret || !header) return false;
	let ts = "";
	const sigs = [];
	for (const part of header.split(",")) {
		const i = part.indexOf("=");
		if (i < 0) continue;
		const k = part.slice(0, i);
		if (k === "t") ts = part.slice(i + 1);
		else if (k === "v1") sigs.push(part.slice(i + 1));
	}
	if (!fresh(parseInt(ts, 10), nowMs)) return false;
	const want = hex(await hmac(te.encode(secret), `${ts}.${body}`));
	return sigs.some((s) => eq(s, want));
}
