package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Postgres is the durable-edition Store — multi-worker safe via
// FOR UPDATE SKIP LOCKED job claims.
type Postgres struct {
	db            *sql.DB
	lastRateSweep atomic.Int64 // unix window of last rate_windows cleanup
}

// OpenPostgres connects to dsn (postgres://...) and migrates the schema.
func OpenPostgres(dsn string) (*Postgres, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	if err := migrate(context.Background(), db, pgMigrationLock, pgMigrations); err != nil {
		db.Close()
		return nil, err
	}
	return &Postgres{db: db}, nil
}

func (p *Postgres) Close() error { return p.db.Close() }

// pgMigrations is the ordered schema history. Never edit a shipped step —
// append a new one.
var pgMigrations = []migration{
	{1, steps(append([]string{
		`CREATE TABLE IF NOT EXISTS jobs(
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			total INTEGER NOT NULL DEFAULT 0,
			done INTEGER NOT NULL DEFAULT 0,
			params JSONB NOT NULL DEFAULT '{}',
			error TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS job_pages(
			job_id TEXT NOT NULL REFERENCES jobs(id),
			url TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			meta JSONB NOT NULL DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`CREATE INDEX IF NOT EXISTS job_pages_job ON job_pages(job_id)`,
		`CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status, created_at)`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS result TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS rate_windows(
			scope TEXT NOT NULL,
			window_start BIGINT NOT NULL,
			count BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY(scope, window_start))`,
	}, pgBillingDDL...)...)},
	{2, steps(
		`ALTER TABLE jobs ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN lease_until TIMESTAMPTZ NOT NULL DEFAULT to_timestamp(0)`,
		`ALTER TABLE jobs ADD COLUMN idem_key TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX jobs_owner ON jobs(owner_id, created_at)`,
		`CREATE UNIQUE INDEX jobs_idem ON jobs(owner_id, kind, idem_key) WHERE idem_key != ''`,
		`ALTER TABLE schedules ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE job_pages ADD COLUMN id BIGSERIAL`,
		`DROP INDEX IF EXISTS job_pages_job`,
		`CREATE INDEX job_pages_job ON job_pages(job_id, id)`,
	)},
	{3, steps(`ALTER TABLE jobs ADD COLUMN lease_token BIGINT NOT NULL DEFAULT 0`)},
}

const pgJobCols = `id,owner_id,kind,status,created_at,updated_at,total,done,params,error,result,lease_token`

func scanPGJob(r rowScanner) (*Job, error) {
	var j Job
	var status string
	if err := r.Scan(&j.ID, &j.OwnerID, &j.Kind, &status, &j.CreatedAt, &j.UpdatedAt,
		&j.Total, &j.Done, &j.Params, &j.Error, &j.Result, &j.Token); err != nil {
		return nil, err
	}
	j.Status = Status(status)
	return &j, nil
}

func (p *Postgres) CreateJob(ctx context.Context, j *Job) error {
	now := time.Now()
	j.CreatedAt, j.UpdatedAt, j.Status = now, now, Queued
	if j.Params == nil {
		j.Params = json.RawMessage(`{}`)
	}
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO jobs(id,owner_id,kind,status,created_at,updated_at,total,done,params,idem_key)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		j.ID, j.OwnerID, j.Kind, string(j.Status), now, now, j.Total, j.Done, j.Params, j.IdemKey)
	return err
}

func (p *Postgres) GetJob(ctx context.Context, id string) (*Job, error) {
	return p.GetJobFor(ctx, AnyOwner, id)
}

func (p *Postgres) GetJobFor(ctx context.Context, owner, id string) (*Job, error) {
	return scanPGJob(p.db.QueryRowContext(ctx,
		`SELECT `+pgJobCols+` FROM jobs WHERE id=$1 AND ($2::text='*' OR owner_id=$2)`, id, owner))
}

func (p *Postgres) JobByIdem(ctx context.Context, owner, kind, key string) (*Job, error) {
	j, err := scanPGJob(p.db.QueryRowContext(ctx,
		`SELECT `+pgJobCols+` FROM jobs WHERE owner_id=$1 AND kind=$2 AND idem_key=$3`, owner, kind, key))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

func (p *Postgres) ListJobs(ctx context.Context, limit int) ([]*Job, error) {
	return p.ListJobsFor(ctx, AnyOwner, limit)
}

func (p *Postgres) ListJobsFor(ctx context.Context, owner string, limit int) ([]*Job, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := p.db.QueryContext(ctx,
		`SELECT `+pgJobCols+` FROM jobs WHERE ($1::text='*' OR owner_id=$1)
		 ORDER BY created_at DESC, id DESC LIMIT $2`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanPGJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (p *Postgres) UpdateJob(ctx context.Context, id string, mutate func(*Job)) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := scanPGJob(tx.QueryRowContext(ctx,
		`SELECT `+pgJobCols+` FROM jobs WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return err
	}
	mutate(j)
	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status=$1, updated_at=now(), total=$2, done=$3, params=$4, error=$5, result=$6 WHERE id=$7`,
		string(j.Status), j.Total, j.Done, j.Params, j.Error, j.Result, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *Postgres) Transition(ctx context.Context, id string, to Status, errMsg string) (bool, error) {
	res, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status=$2, error=$3, lease_until=to_timestamp(0), updated_at=now()
		 WHERE id=$1 AND status IN ('queued','running')`, id, string(to), errMsg)
	return affected(res, err)
}

func (p *Postgres) SetTotal(ctx context.Context, id string, token int64, total int) error {
	return fenced(p.db.ExecContext(ctx,
		`UPDATE jobs SET total=$3, updated_at=now() WHERE id=$1 AND lease_token=$2`, id, token, total))
}

func (p *Postgres) SetResult(ctx context.Context, id string, token int64, result string) error {
	return fenced(p.db.ExecContext(ctx,
		`UPDATE jobs SET result=$3, updated_at=now() WHERE id=$1 AND lease_token=$2`, id, token, result))
}

func (p *Postgres) Finish(ctx context.Context, id string, token int64, to Status, errMsg string) (bool, error) {
	res, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status=$3, error=$4, lease_until=to_timestamp(0), updated_at=now()
		 WHERE id=$1 AND lease_token=$2 AND status IN ('queued','running')`, id, token, string(to), errMsg)
	return affected(res, err)
}

// ClaimJob is the real SKIP LOCKED claim — many workers can poll safely. It
// also reclaims running jobs whose lease expired (worker crashed).
func (p *Postgres) ClaimJob(ctx context.Context, lease time.Duration) (*Job, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM jobs
		 WHERE status='queued' OR (status='running' AND lease_until < now())
		 ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, ErrNoJob
	}
	if err != nil {
		return nil, err
	}
	// A reclaimed job restarts from scratch: drop what the crashed worker
	// stored (a queued job has none), so done and job_pages stay in step.
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_pages WHERE job_id=$1`, id); err != nil {
		return nil, err
	}
	j, err := scanPGJob(tx.QueryRowContext(ctx,
		`UPDATE jobs SET status='running', updated_at=now(), lease_token=lease_token+1, done=0,
		 lease_until = now() + make_interval(secs => $2)
		 WHERE id=$1 RETURNING `+pgJobCols, id, lease.Seconds()))
	if err != nil {
		return nil, err
	}
	return j, tx.Commit()
}

func (p *Postgres) Heartbeat(ctx context.Context, id string, token int64, lease time.Duration) (bool, error) {
	res, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET lease_until = now() + make_interval(secs => $3), updated_at=now()
		 WHERE id=$1 AND lease_token=$2 AND status='running'`, id, token, lease.Seconds())
	return affected(res, err)
}

func (p *Postgres) Requeue(ctx context.Context, id string, token int64) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status='queued', done=0, lease_until=to_timestamp(0), updated_at=now()
		 WHERE id=$1 AND lease_token=$2 AND status='running'`, id, token)
	if err := fenced(res, err); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_pages WHERE job_id=$1`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *Postgres) PutPage(ctx context.Context, jobID string, token int64, pg JobPage) error {
	meta := pg.Meta
	if meta == nil {
		meta = json.RawMessage(`{}`)
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fenced(tx.ExecContext(ctx,
		`UPDATE jobs SET done = done + 1, updated_at=now() WHERE id=$1 AND lease_token=$2`, jobID, token)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO job_pages(job_id,url,title,body,meta) VALUES ($1,$2,$3,$4,$5)`,
		jobID, pg.URL, pg.Title, pg.Body, meta); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *Postgres) Pages(ctx context.Context, jobID string, limit, offset int) ([]JobPage, error) {
	return p.queryPages(ctx, jobID, 0, limit, offset)
}

func (p *Postgres) PagesAfter(ctx context.Context, jobID string, after int64, limit int) ([]JobPage, error) {
	return p.queryPages(ctx, jobID, after, limit, 0)
}

func (p *Postgres) queryPages(ctx context.Context, jobID string, after int64, limit, offset int) ([]JobPage, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := p.db.QueryContext(ctx,
		`SELECT id,url,title,body,meta,created_at FROM job_pages
		 WHERE job_id=$1 AND id>$2 ORDER BY id LIMIT $3 OFFSET $4`, jobID, after, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobPage
	for rows.Next() {
		var pg JobPage
		if err := rows.Scan(&pg.ID, &pg.URL, &pg.Title, &pg.Body, &pg.Meta, &pg.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, pg)
	}
	return out, rows.Err()
}

// RateCheck is a fixed-window counter shared by every webxd replica —
// one UPSERT per keyed request, atomic under Postgres. Approximate by
// design (hard window edges, bursts can straddle) — documented tradeoff.
func (p *Postgres) RateCheck(ctx context.Context, scope string, limit, windowSec int) (bool, error) {
	if windowSec <= 0 {
		windowSec = 60
	}
	window := time.Now().Unix() / int64(windowSec)
	var count int64
	err := p.db.QueryRowContext(ctx,
		`INSERT INTO rate_windows(scope,window_start,count) VALUES($1,$2,1)
		 ON CONFLICT(scope,window_start) DO UPDATE SET count=rate_windows.count+1
		 RETURNING count`, scope, window).Scan(&count)
	if err != nil {
		return false, err
	}
	if p.lastRateSweep.Load() != window {
		p.lastRateSweep.Store(window)
		_, _ = p.db.ExecContext(context.Background(),
			`DELETE FROM rate_windows WHERE window_start < $1`, window-2)
	}
	return count <= int64(limit), nil
}

// SweepFinished drops terminal jobs past the cutoff along with their pages.
func (p *Postgres) SweepFinished(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM job_pages WHERE job_id IN
		 (SELECT id FROM jobs WHERE status IN ('done','failed','cancelled') AND updated_at < $1)`,
		cutoff); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM jobs WHERE status IN ('done','failed','cancelled') AND updated_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

var _ Store = (*Postgres)(nil)
