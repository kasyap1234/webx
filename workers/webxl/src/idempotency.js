// Atomic idempotency on D1.
//
// Why D1 and not KV: KV is eventually consistent (a retry hitting another
// location can miss a fresh write) and has no compare-and-set, so
// check-then-put lets concurrent deliveries both mint a license. A D1
// PRIMARY KEY + INSERT OR IGNORE is a single serialised write: exactly one
// caller sees changes === 1. (A Durable Object would also work, but needs a
// class + migration for what is one table row; D1 is also free-tier.)
//
// Flow: claim → mint/deliver → on failure release, so the provider's retry
// isn't swallowed as a duplicate. Schema: workers/webxl/schema.sql.

const RETENTION_S = 60 * 60 * 24 * 90;

// → true when this caller owns the key; false when already claimed.
export async function claim(db, key) {
	const r = await db
		.prepare("INSERT OR IGNORE INTO fulfilled (key, claimed_at) VALUES (?1, ?2)")
		.bind(key, Math.floor(Date.now() / 1000))
		.run();
	return r.meta.changes === 1;
}

export async function release(db, key) {
	await db.prepare("DELETE FROM fulfilled WHERE key = ?1").bind(key).run();
}

// Housekeeping, run off the request path.
export async function prune(db) {
	await db
		.prepare("DELETE FROM fulfilled WHERE claimed_at < ?1")
		.bind(Math.floor(Date.now() / 1000) - RETENTION_S)
		.run();
}
