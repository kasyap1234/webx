// Provider payloads → normalized order. Mirrors internal/fulfill (Go).
//
// Rules (same as Go): only *paid* events produce an order; the idempotency key
// identifies the payment (not the webhook delivery), so Stripe's
// checkout.session.completed and async_payment_succeeded for one session share
// a key; unknown products are never defaulted to a tier (see tiers.js).

const parse = (body) => {
	try { return JSON.parse(body); } catch { return null; }
};

// Polar order.paid — fires per billing cycle, so renewals re-issue licenses.
export function polarOrder(body) {
	const ev = parse(body);
	if (!ev || ev.type !== "order.paid") return null;
	const d = ev.data || {};
	if (d.status && d.status !== "paid") return null;
	return {
		key: "polar:order:" + (d.id || ev.id || ""),
		email: d.customer?.email || "",
		productID: d.product_id || d.product?.id || "",
		tier: "",
	};
}

// Stripe: returns an order, or null for events we don't fulfil. Throws on a
// transient price-lookup failure so the caller answers 5xx and Stripe retries.
export async function stripeOrder(env, body, fetchFn = fetch) {
	const ev = parse(body);
	if (!ev) return null;
	const o = ev.data?.object || {};
	switch (ev.type) {
		case "checkout.session.completed":
			// Delayed payment methods complete as "unpaid"; wait for async_payment_succeeded.
			if (o.payment_status !== "paid") return null;
			// falls through
		case "checkout.session.async_payment_succeeded":
			return {
				key: "stripe:session:" + o.id,
				email: o.customer_details?.email || o.customer_email || "",
				productID: await stripeSessionPrice(env, o.id, fetchFn),
				tier: o.metadata?.tier || "",
			};
		case "invoice.payment_succeeded":
			// First invoice is covered by the checkout session event.
			if (o.billing_reason === "subscription_create") return null;
			if (o.status && o.status !== "paid") return null;
			return {
				key: "stripe:invoice:" + o.id,
				email: o.customer_email || "",
				productID: o.lines?.data?.find((l) => l.price?.id)?.price.id || "",
				tier: "",
			};
		default:
			return null;
	}
}

// Session payload lacks the price — one API call for line items when keyed.
async function stripeSessionPrice(env, sessionID, fetchFn) {
	if (!env.STRIPE_SECRET_KEY || !sessionID) return "";
	const base = env.STRIPE_API_BASE || "https://api.stripe.com";
	const r = await fetchFn(`${base}/v1/checkout/sessions/${encodeURIComponent(sessionID)}/line_items?limit=1`,
		{ headers: { Authorization: `Bearer ${env.STRIPE_SECRET_KEY}` } });
	if (!r.ok) throw new Error(`stripe line_items: ${r.status}`);
	const j = await r.json();
	return j.data?.[0]?.price?.id || "";
}
