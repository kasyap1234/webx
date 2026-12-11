// Tier resolution. Never defaults: an order whose product isn't mapped (and has
// no valid tier override) resolves to null and must not receive a license.

export const TIER_FEATURES = {
	pro: ["multikey", "rbac", "audit"],
	enterprise: ["multikey", "rbac", "audit", "zdr", "priorityq"],
};
export const TIER_DAYS = { pro: 35, enterprise: 400 };

const isTier = (t) => Object.hasOwn(TIER_DAYS, t);

// "id:tier[:days],id2:tier" — missing days → per-tier default.
export function parseProductMap(s) {
	const m = {};
	for (const part of (s || "").split(",")) {
		const f = part.trim().split(":");
		if (f.length < 2 || !isTier(f[1])) continue;
		m[f[0]] = { tier: f[1], days: parseInt(f[2], 10) || TIER_DAYS[f[1]] };
	}
	return m;
}

// → { tier, days } or null when unmapped.
export function resolveTier(env, order) {
	const maps = { ...parseProductMap(env.POLAR_TIERS), ...parseProductMap(env.STRIPE_TIERS) };
	const rule = Object.hasOwn(maps, order.productID) ? maps[order.productID] : undefined;
	const tier = isTier(order.tier) ? order.tier : rule?.tier;
	if (!tier) return null;
	return { tier, days: tier === rule?.tier ? rule.days : TIER_DAYS[tier] };
}
