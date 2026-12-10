// Mint + sign a webx license. Wire-compatible with internal/license (Go).

import { b64, b64d } from "./verify.js";
import { TIER_FEATURES } from "./tiers.js";

const te = new TextEncoder();

// Go's json.Marshal HTML-escapes <>& and U+2028/9 inside strings — the
// canonical claims must be byte-identical to what webx verifies.
const goEscape = (s) => s
	.replace(/&/g, "\\u0026").replace(/</g, "\\u003c").replace(/>/g, "\\u003e")
	.replace(/\u2028/g, "\\u2028").replace(/\u2029/g, "\\u2029");

const rfc3339 = (d) => d.toISOString().replace(/\.\d+Z$/, "Z");

// lic_YYYYMMDD_<hex> — mirrors license.NewID (hex of unix-nano).
function licID(now) {
	const ymd = now.toISOString().slice(0, 10).replace(/-/g, "");
	const nano = BigInt(now.getTime()) * 1000000n +
		BigInt(crypto.getRandomValues(new Uint32Array(1))[0]);
	return `lic_${ymd}_${nano.toString(16)}`;
}

// Workers' raw import accepts public keys only; a private key imports as
// PKCS8 — RFC 8410 fixed prefix + 32-byte seed (WEBX_MAINTAINER_SEED).
const PKCS8_PREFIX = new Uint8Array([
	0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06,
	0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04, 0x20,
]);

// Sign claimsView — uppercase keys, struct order, exactly as Go marshals it.
async function sign(env, lic) {
	const claims = {
		ID: lic.id, Email: lic.email, Tier: lic.tier,
		Issued: lic.issued, Expires: lic.expires, Features: lic.features,
	};
	const pkcs8 = new Uint8Array(48);
	pkcs8.set(PKCS8_PREFIX);
	pkcs8.set(b64d(env.WEBX_MAINTAINER_SEED), PKCS8_PREFIX.length);
	const key = await crypto.subtle.importKey("pkcs8", pkcs8, { name: "Ed25519" }, false, ["sign"]);
	const sig = await crypto.subtle.sign("Ed25519", key, te.encode(goEscape(JSON.stringify(claims))));
	return b64(new Uint8Array(sig));
}

// → { lic, raw } where raw is the MarshalIndent-equivalent license file.
export async function mintLicense(env, { email, tier, days }, now = new Date()) {
	const lic = {
		id: licID(now),
		email,
		tier,
		issued: rfc3339(now),
		expires: rfc3339(new Date(now.getTime() + days * 86400e3)),
		features: TIER_FEATURES[tier] || [],
	};
	lic.sig = await sign(env, lic);
	// lowercase keys, license-schema order, 2-space indent, Go escaping
	const ordered = {
		id: lic.id, email: lic.email, tier: lic.tier,
		issued: lic.issued, expires: lic.expires,
		features: lic.features, sig: lic.sig,
	};
	return { lic, raw: goEscape(JSON.stringify(ordered, null, 2)) };
}
