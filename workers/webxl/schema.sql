-- Idempotency ledger for webxl. Apply once:
--   wrangler d1 create webxl
--   wrangler d1 execute webxl --remote --file=schema.sql
CREATE TABLE IF NOT EXISTS fulfilled (
  key        TEXT PRIMARY KEY,
  claimed_at INTEGER NOT NULL
) WITHOUT ROWID;
