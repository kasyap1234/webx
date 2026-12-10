// License delivery: Resend email, or a KV mailbox spool when unconfigured.

import { b64, eq } from "./verify.js";

const MAILBOX_TTL_S = 60 * 60 * 24 * 30; // unsent licenses live 30d in KV
const te = new TextEncoder();
const esc = (s) => String(s).replace(/[&<>"]/g, (c) => `&#${c.charCodeAt(0)};`);

export async function deliver(env, email, lic, raw, fetchFn = fetch) {
	if (env.RESEND_API_KEY && env.LICENSE_FROM) {
		const r = await fetchFn("https://api.resend.com/emails", {
			method: "POST",
			headers: {
				Authorization: `Bearer ${env.RESEND_API_KEY}`,
				"Content-Type": "application/json",
			},
			body: JSON.stringify({
				from: env.LICENSE_FROM,
				to: [email],
				subject: `Your webx ${lic.tier} license`,
				html: `<p>Thanks — your webx <b>${esc(lic.tier)}</b> license is attached.</p>
<p>Install it on your deployment:</p>
<pre>webx license install webx-license.json</pre>
<p>Tier: ${esc(lic.tier)} · License: ${esc(lic.id)} · Expires: ${esc(lic.expires)}<br>
Subscriptions renew the license automatically — each billing cycle emails a fresh file.</p>`,
				attachments: [{ filename: "webx-license.json", content: b64(te.encode(raw)) }],
			}),
		});
		if (!r.ok) throw new Error(`resend: ${r.status} ${await r.text()}`);
		return;
	}
	// Mailbox fallback — retrievable via GET /mailbox with ADMIN_TOKEN.
	const safe = email.replace(/@/g, "_at_").replace(/[\\/]/g, "_");
	await env.MAILBOX.put(`mbx:${safe}:${lic.id}`, raw, { expirationTtl: MAILBOX_TTL_S });
}

// GET /mailbox — lists + serves spooled licenses when Resend is unconfigured.
export async function mailboxList(req, env) {
	const auth = req.headers.get("Authorization") || "";
	if (!env.ADMIN_TOKEN || !eq(auth, `Bearer ${env.ADMIN_TOKEN}`)) {
		return Response.json({ error: "unauthorized" }, { status: 401 });
	}
	const key = new URL(req.url).searchParams.get("key");
	if (key) {
		const v = key.startsWith("mbx:") ? await env.MAILBOX.get(key) : null;
		return v ? new Response(v, { headers: { "content-type": "application/json" } })
			: new Response("gone", { status: 404 });
	}
	const list = await env.MAILBOX.list({ prefix: "mbx:" });
	return Response.json(list.keys.map((k) => k.name));
}
