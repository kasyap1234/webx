package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// migration is one forward-only schema step. Versions are applied in order,
// each inside its own transaction, and recorded in schema_migrations so a
// step never runs twice — across restarts or concurrent replicas.
type migration struct {
	version int
	up      func(ctx context.Context, tx *sql.Tx) error
}

// pgMigrationLock serialises concurrent webxd replicas migrating the same
// database; pg_advisory_xact_lock releases when the transaction ends.
const pgMigrationLock = `SELECT pg_advisory_xact_lock(129812347)`

// steps runs plain statements in order.
func steps(stmts ...string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%.60s: %w", q, err)
			}
		}
		return nil
	}
}

// migrate applies every pending migration. lockSQL, when non-empty, runs
// first in each transaction to serialise concurrent migrators.
func migrate(ctx context.Context, db *sql.DB, lockSQL string, migs []migration) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations(
			version INTEGER PRIMARY KEY,
			applied_at BIGINT NOT NULL)`); err != nil {
		return err
	}
	for _, m := range migs {
		if err := applyMigration(ctx, db, lockSQL, m); err != nil {
			return fmt.Errorf("store: migration %d: %w", m.version, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, lockSQL string, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if lockSQL != "" {
		if _, err := tx.ExecContext(ctx, lockSQL); err != nil {
			return err
		}
	}
	var applied int
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT COUNT(*) FROM schema_migrations WHERE version=%d`, m.version)).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	if err := m.up(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO schema_migrations(version,applied_at) VALUES(%d,%d)`, m.version, time.Now().Unix())); err != nil {
		return err
	}
	return tx.Commit()
}
