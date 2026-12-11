import { test } from "node:test";
import assert from "node:assert/strict";
import { createHmac } from "node:crypto";
import worker from "../src/index.js";

const STRIPE_SECRET = "whsec_test";
const SEED = Buffer.alloc(32, 7).toString("base64");

// Minimal in-memory D1/KV doubles — just the calls the worker makes.
function fakeDB() {
	const rows = new Map();
	return {
		rows,
		prepare(sql) {
			return {
				bind(...args) {
					return {
						async run() {
							if (sql.startsWith("INSERT OR IGNORE")) {
								if (rows.has(args[0])) return { meta: { changes: 0 } };
								rows.set(args[0], args[1]);
								return { meta: { changes: 1 } };
							}
							if (sql.startsWith("DELETE FROM fulfilled WHERE key")) rows.delete(args[0]);
							return { meta: { changes: 0 } };
						},
					};
				},
			};
		},
	};
}
function fakeKV() {
	const m = new Map();
	return {
		m,
		put: async (k, v) => void m.set(k, v),
		get: async (k) => m.get(k) ?? null,
		list: async ({ prefix = "" } = {}) => ({
			keys: [...m.keys()].filter((k) => k.startsWith(prefix)).map((name) => ({ name })),
		}),
	};
}

const mkEnv = (over = {}) => ({
	DB: fakeDB(),
	MAILBOX: fakeKV(),
	STRIPE_WEBHOOK_SECRET: STRIPE_SECRET,
	WEBX_MAINTAINER_SEED: SEED,
	STRIPE_TIERS: "price_pro:pro",
	...over,
});
const ctx = { waitUntil: (p) => void Promise.resolve(p).catch(() => {}) };

function stripeReq(event) {
	const body = JSON.stringify(event);
	const t = Math.floor(Date.now() / 1000);
	const sig = createHmac("sha256", STRIPE_SECRET).update(`${t}.${body}`).digest("hex");
	return new Request("https://x/webhooks/stripe", {
		method: "POST",
		headers: { "Stripe-Signature": `t=${t},v1=${sig}` },
		body,
	});
}

const invoice = (id, reason = "subscription_cycle", price = "price_pro") => ({
	id: "evt_" + id,
	type: "invoice.payment_succeeded",
	data: { object: { id, billing_reason: reason, customer_email: "a@b.c", lines: { data: [{ price: { id: price } }] } } },
});

test("rejects bad signature", async () => {
	const req = new Request("https://x/webhooks/stripe", {
		method: "POST", headers: { "Stripe-Signature": "t=1,v1=00" }, body: "{}",
	});
	assert.equal((await worker.fetch(req, mkEnv(), ctx)).status, 401);
});

test("mailbox listing needs the exact admin token", async () => {
	const env = mkEnv({ ADMIN_TOKEN: "s3cret" });
	const get = (auth) => worker.fetch(
		new Request("https://x/mailbox", { headers: auth ? { Authorization: auth } : {} }), env, ctx);
	assert.equal((await get()).status, 401);
	assert.equal((await get("Bearer s3cre")).status, 401);
	assert.equal((await get("Bearer s3cret!")).status, 401);
	assert.equal((await get("Bearer s3cret")).status, 200);
	assert.equal((await worker.fetch(new Request("https://x/mailbox"), mkEnv(), ctx)).status, 401);
});

test("paid renewal issues a license into the mailbox, once", async () => {
	const env = mkEnv();
	const r1 = await worker.fetch(stripeReq(invoice("in_1")), env, ctx);
	const j1 = await r1.json();
	assert.match(j1.license, /^lic_\d{8}_/);
	assert.equal(env.MAILBOX.m.size, 1);
	const lic = JSON.parse([...env.MAILBOX.m.values()][0]);
	assert.equal(lic.tier, "pro");
	assert.ok(lic.sig);

	// retry with a different event id but same invoice → dup
	const j2 = await (await worker.fetch(stripeReq({ ...invoice("in_1"), id: "evt_other" }), env, ctx)).json();
	assert.equal(j2.license, "dup");
	assert.equal(env.MAILBOX.m.size, 1);
});

test("concurrent deliveries mint exactly one license", async () => {
	const env = mkEnv();
	const rs = await Promise.all(
		Array.from({ length: 8 }, () => worker.fetch(stripeReq(invoice("in_race")), env, ctx)));
	const bodies = await Promise.all(rs.map((r) => r.json()));
	assert.equal(bodies.filter((b) => b.license !== "dup").length, 1);
	assert.equal(env.MAILBOX.m.size, 1);
});

test("unmapped product: 200, no license, never defaults to pro", async () => {
	const env = mkEnv();
	const r = await worker.fetch(stripeReq(invoice("in_2", "subscription_cycle", "price_unknown")), env, ctx);
	assert.equal(r.status, 200);
	assert.equal((await r.json()).rejected, "unmapped_product");
	assert.equal(env.MAILBOX.m.size, 0);
	assert.equal(env.DB.rows.size, 0);
});

test("unpaid checkout session is not fulfilled", async () => {
	const env = mkEnv();
	const ev = {
		id: "evt_s", type: "checkout.session.completed",
		data: { object: { id: "cs_1", payment_status: "unpaid", customer_details: { email: "a@b.c" }, metadata: { tier: "pro" } } },
	};
	const j = await (await worker.fetch(stripeReq(ev), env, ctx)).json();
	assert.equal(j.skipped, true);
	assert.equal(env.MAILBOX.m.size, 0);
});

test("async_payment_succeeded fulfils; claim released when delivery fails", async () => {
	const env = mkEnv({ RESEND_API_KEY: "re_x", LICENSE_FROM: "x <x@y.z>" });
	const ev = {
		id: "evt_a", type: "checkout.session.async_payment_succeeded",
		data: { object: { id: "cs_2", payment_status: "paid", customer_details: { email: "a@b.c" }, metadata: { tier: "pro" } } },
	};
	const realFetch = globalThis.fetch;
	globalThis.fetch = async () => new Response("boom", { status: 500 });
	try {
		assert.equal((await worker.fetch(stripeReq(ev), env, ctx)).status, 500);
		assert.equal(env.DB.rows.size, 0, "claim must be released on failure");
		globalThis.fetch = async () => new Response("{}", { status: 200 });
		const j = await (await worker.fetch(stripeReq(ev), env, ctx)).json();
		assert.match(j.license, /^lic_/);
	} finally {
		globalThis.fetch = realFetch;
	}
});
