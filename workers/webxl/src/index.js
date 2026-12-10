// webxl on Workers — payment webhook → signed webx license → email.
// Port of internal/fulfill: same wire formats, same license schema, same rules
// (paid-only, unmapped products rejected, atomic idempotency).
//
// Bindings (wrangler.toml): DB (D1, idempotency), MAILBOX (KV, spool).
// Secrets (wrangler secret put): WEBX_MAINTAINER_SEED, POLAR_WEBHOOK_SECRET,
// STRIPE_WEBHOOK_SECRET, STRIPE_SECRET_KEY, RESEND_API_KEY, ADMIN_TOKEN.
// Vars: LICENSE_FROM, POLAR_TIERS, STRIPE_TIERS.

import { verifyPolar, verifyStripe } from "./verify.js";
import { polarOrder, stripeOrder } from "./orders.js";
import { resolveTier } from "./tiers.js";
import { mintLicense } from "./license.js";
import { deliver, mailboxList } from "./deliver.js";
import { claim, release, prune } from "./idempotency.js";

const json = (body, status = 200) => Response.json(body, { status });
const unauth = () => json({ error: "bad signature" }, 401);

export default {
	async fetch(req, env, ctx) {
		const { pathname } = new URL(req.url);
		if (req.method === "GET" && pathname === "/health") return json({ ok: true, service: "webxl" });
		if (req.method === "GET" && pathname === "/mailbox") return mailboxList(req, env);
		if (req.method !== "POST") return new Response("method not allowed", { status: 405 });

		const body = await req.text();
		let order;
		try {
			if (pathname === "/webhooks/polar") {
				if (!(await verifyPolar(env, req.headers, body))) return unauth();
				order = polarOrder(body);
			} else if (pathname === "/webhooks/stripe") {
				if (!(await verifyStripe(env, req.headers.get("Stripe-Signature"), body))) return unauth();
				order = await stripeOrder(env, body);
			} else {
				return new Response("not found", { status: 404 });
			}
		} catch (err) {
			console.error("order lookup failed:", err.message);
			return json({ error: "upstream" }, 502); // transient → provider retries
		}
		if (!order || !order.email) return json({ ok: true, skipped: true });
		return fulfill(env, ctx, order);
	},
};

async function fulfill(env, ctx, order) {
	const rule = resolveTier(env, order);
	if (!rule) {
		// Config gap, not a transient fault: ack (200) so the provider stops
		// retrying, issue nothing, and leave a log line for the maintainer.
		console.error(`REJECTED ${order.key} (${order.email}): product ${JSON.stringify(order.productID)} not mapped to a tier`);
		return json({ ok: true, rejected: "unmapped_product" });
	}
	if (!(await claim(env.DB, order.key))) return json({ ok: true, license: "dup" });
	try {
		const { lic, raw } = await mintLicense(env, { email: order.email, ...rule });
		await deliver(env, order.email, lic, raw);
		ctx.waitUntil(prune(env.DB).catch(() => {}));
		return json({ ok: true, license: lic.id });
	} catch (err) {
		await release(env.DB, order.key).catch(() => {});
		console.error(`fulfill ${order.key}:`, err.message);
		return json({ error: "fulfill" }, 500); // provider retries with backoff
	}
}
