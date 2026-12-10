package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// SQLite is the lite-edition Store — one file, zero services.
type SQLite struct {
	db            *sql.DB
	lastRateSweep atomic.Int64 // unix minute of last rate_windows cleanup
}

// OpenSQLite opens (or creates) the job store. Empty path → ~/.webx/jobs.db.
func OpenSQLite(path string) (*SQLite, error) {
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".webx", "jobs.db")
		} else {
			path = filepath.Join(os.TempDir(), "webx-jobs.db")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// _txlock=immediate takes the write lock at BEGIN, so read-then-write
	// transactions (claim, requeue, update) never deadlock on upgrade.
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	if err := migrate(context.Background(), db, "", sqliteMigrations); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLite{db: db}, nil
}

func (s *SQLite) Close() error { return s.db.Close() }

// sqliteMigrations is the ordered schema history. Never edit a shipped step —
// append a new one.
var sqliteMigrations = []migration{
	{1, func(ctx context.Context, tx *sql.Tx) error {
		if err := steps(
			`CREATE TABLE IF NOT EXISTS jobs(
				id TEXT PRIMARY KEY,
				kind TEXT NOT NULL,
				status TEXT NOT NULL,
				created_at INTEGER NOT NULL,
				updated_at INTEGER NOT NULL,
				total INTEGER NOT NULL DEFAULT 0,
				done INTEGER NOT NULL DEFAULT 0,
				params TEXT NOT NULL,
				error TEXT NOT NULL DEFAULT '',
				result TEXT NOT NULL DEFAULT '')`,
			`CREATE TABLE IF NOT EXISTS job_pages(
				job_id TEXT NOT NULL,
				url TEXT NOT NULL,
				title TEXT NOT NULL DEFAULT '',
				body TEXT NOT NULL DEFAULT '',
				meta TEXT NOT NULL DEFAULT '',
				created_at INTEGER NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS job_pages_job ON job_pages(job_id)`,
			`CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status, created_at)`,
			`CREATE TABLE IF NOT EXISTS rate_windows(
				scope TEXT NOT NULL,
				window_start INTEGER NOT NULL,
				count INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY(scope, window_start))`,
		)(ctx, tx); err != nil {
			return err
		}
		// Databases created before the result column shipped lack it.
		if err := addColumnIfMissing(ctx, tx, "jobs", "result", `TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, sqliteBillingDDL)
		return err
	}},
	{2, steps(
		`ALTER TABLE jobs ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE jobs ADD COLUMN lease_until INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE jobs ADD COLUMN idem_key TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX jobs_owner ON jobs(owner_id, created_at)`,
		`CREATE UNIQUE INDEX jobs_idem ON jobs(owner_id, kind, idem_key) WHERE idem_key != ''`,
		`ALTER TABLE schedules ADD COLUMN owner_id TEXT NOT NULL DEFAULT ''`,
		// Explicit integer key: rowids of a keyless table can be renumbered
		// by VACUUM, which would corrupt keyset cursors.
		`CREATE TABLE job_pages_v2(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_id TEXT NOT NULL,
			url TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			meta TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL)`,
		`INSERT INTO job_pages_v2(job_id,url,title,body,meta,created_at)
			SELECT job_id,url,title,body,meta,created_at FROM job_pages ORDER BY rowid`,
		`DROP TABLE job_pages`,
		`ALTER TABLE job_pages_v2 RENAME TO job_pages`,
		`CREATE INDEX job_pages_job ON job_pages(job_id, id)`,
	)},
	{3, steps(`ALTER TABLE jobs ADD COLUMN lease_token INTEGER NOT NULL DEFAULT 0`)},
}

func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, col, def string) error {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, table, col).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+col+` `+def)
	return err
}

const sqliteJobCols = `id,owner_id,kind,status,created_at,updated_at,total,done,params,error,result,lease_token`

type rowScanner interface{ Scan(dest ...any) error }

func scanSQLiteJob(r rowScanner) (*Job, error) {
	var j Job
	var created, updated int64
	var params, status string
	if err := r.Scan(&j.ID, &j.OwnerID, &j.Kind, &status, &created, &updated,
		&j.Total, &j.Done, &params, &j.Error, &j.Result, &j.Token); err != nil {
		return nil, err
	}
	j.Status = Status(status)
	j.CreatedAt, j.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	j.Params = json.RawMessage(params)
	return &j, nil
}

func (s *SQLite) CreateJob(ctx context.Context, j *Job) error {
	now := time.Now()
	j.CreatedAt, j.UpdatedAt, j.Status = now, now, Queued
	if j.Params == nil {
		j.Params = json.RawMessage(`{}`)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO jobs(id,owner_id,kind,status,created_at,updated_at,total,done,params,idem_key)
		 VALUES (?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.OwnerID, j.Kind, j.Status, now.Unix(), now.Unix(), j.Total, j.Done, string(j.Params), j.IdemKey)
	return err
}

func (s *SQLite) GetJob(ctx context.Context, id string) (*Job, error) {
	return s.GetJobFor(ctx, AnyOwner, id)
}

func (s *SQLite) GetJobFor(ctx context.Context, owner, id string) (*Job, error) {
	return scanSQLiteJob(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteJobCols+` FROM jobs WHERE id=?1 AND (?2='*' OR owner_id=?2)`, id, owner))
}

func (s *SQLite) JobByIdem(ctx context.Context, owner, kind, key string) (*Job, error) {
	j, err := scanSQLiteJob(s.db.QueryRowContext(ctx,
		`SELECT `+sqliteJobCols+` FROM jobs WHERE owner_id=? AND kind=? AND idem_key=?`, owner, kind, key))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

func (s *SQLite) ListJobs(ctx context.Context, limit int) ([]*Job, error) {
	return s.ListJobsFor(ctx, AnyOwner, limit)
}

func (s *SQLite) ListJobsFor(ctx context.Context, owner string, limit int) ([]*Job, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sqliteJobCols+` FROM jobs WHERE (?1='*' OR owner_id=?1)
		 ORDER BY created_at DESC, id DESC LIMIT ?2`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanSQLiteJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *SQLite) UpdateJob(ctx context.Context, id string, mutate func(*Job)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := scanSQLiteJob(tx.QueryRowContext(ctx,
		`SELECT `+sqliteJobCols+` FROM jobs WHERE id=?`, id))
	if err != nil {
		return err
	}
	mutate(j)
	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status=?, updated_at=?, total=?, done=?, params=?, error=?, result=? WHERE id=?`,
		string(j.Status), time.Now().Unix(), j.Total, j.Done, string(j.Params), j.Error, j.Result, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) Transition(ctx context.Context, id string, to Status, errMsg string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET status=?, error=?, lease_until=0, updated_at=?
		 WHERE id=? AND status IN ('queued','running')`,
		string(to), errMsg, time.Now().Unix(), id)
	return affected(res, err)
}

func (s *SQLite) SetTotal(ctx context.Context, id string, token int64, total int) error {
	return fenced(s.db.ExecContext(ctx,
		`UPDATE jobs SET total=?, updated_at=? WHERE id=? AND lease_token=?`, total, time.Now().Unix(), id, token))
}

func (s *SQLite) SetResult(ctx context.Context, id string, token int64, result string) error {
	return fenced(s.db.ExecContext(ctx,
		`UPDATE jobs SET result=?, updated_at=? WHERE id=? AND lease_token=?`, result, time.Now().Unix(), id, token))
}

func (s *SQLite) Finish(ctx context.Context, id string, token int64, to Status, errMsg string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET status=?, error=?, lease_until=0, updated_at=?
		 WHERE id=? AND lease_token=? AND status IN ('queued','running')`,
		string(to), errMsg, time.Now().Unix(), id, token)
	return affected(res, err)
}

// ClaimJob atomically takes the oldest queued job — or a running job whose
// lease lapsed because its worker died — under a fresh lease. The immediate
// transaction is the lite equivalent of Postgres `FOR UPDATE SKIP LOCKED`.
func (s *SQLite) ClaimJob(ctx context.Context, lease time.Duration) (*Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now()
	var id string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM jobs
		 WHERE status='queued' OR (status='running' AND lease_until < ?)
		 ORDER BY created_at, id LIMIT 1`, now.Unix()).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, ErrNoJob
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status='running', lease_until=?, lease_token=lease_token+1, updated_at=?, done=0 WHERE id=?`,
		now.Add(lease).Unix(), now.Unix(), id); err != nil {
		return nil, err
	}
	// A reclaimed job restarts from scratch: drop what the crashed worker
	// stored (a queued job has none), so done and job_pages stay in step.
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_pages WHERE job_id=?`, id); err != nil {
		return nil, err
	}
	j, err := scanSQLiteJob(tx.QueryRowContext(ctx, `SELECT `+sqliteJobCols+` FROM jobs WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return j, tx.Commit()
}

func (s *SQLite) Heartbeat(ctx context.Context, id string, token int64, lease time.Duration) (bool, error) {
	now := time.Now()
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET lease_until=?, updated_at=? WHERE id=? AND lease_token=? AND status='running'`,
		now.Add(lease).Unix(), now.Unix(), id, token)
	return affected(res, err)
}

func (s *SQLite) Requeue(ctx context.Context, id string, token int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status='queued', done=0, lease_until=0, updated_at=?
		 WHERE id=? AND lease_token=? AND status='running'`, time.Now().Unix(), id, token)
	if err := fenced(res, err); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_pages WHERE job_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) PutPage(ctx context.Context, jobID string, token int64, p JobPage) error {
	meta := p.Meta
	if meta == nil {
		meta = json.RawMessage(`{}`)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if err := fenced(tx.ExecContext(ctx,
		`UPDATE jobs SET done = done + 1, updated_at=? WHERE id=? AND lease_token=?`, now, jobID, token)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO job_pages(job_id,url,title,body,meta,created_at) VALUES (?,?,?,?,?,?)`,
		jobID, p.URL, p.Title, p.Body, string(meta), now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLite) Pages(ctx context.Context, jobID string, limit, offset int) ([]JobPage, error) {
	return s.queryPages(ctx, jobID, 0, limit, offset)
}

func (s *SQLite) PagesAfter(ctx context.Context, jobID string, after int64, limit int) ([]JobPage, error) {
	return s.queryPages(ctx, jobID, after, limit, 0)
}

func (s *SQLite) queryPages(ctx context.Context, jobID string, after int64, limit, offset int) ([]JobPage, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id,url,title,body,meta,created_at FROM job_pages
		 WHERE job_id=? AND id>? ORDER BY id LIMIT ? OFFSET ?`, jobID, after, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobPage
	for rows.Next() {
		var p JobPage
		var meta string
		var created int64
		if err := rows.Scan(&p.ID, &p.URL, &p.Title, &p.Body, &meta, &created); err != nil {
			return nil, err
		}
		p.Meta = json.RawMessage(meta)
		p.CreatedAt = time.Unix(created, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// RateCheck is a fixed-window counter shared by every process on this
// store — one UPSERT per keyed request, atomic under WAL + busy_timeout.
// Approximate by design: hard edges at window boundaries, and a burst can
// straddle two windows. That tradeoff is documented and cheap.
func (s *SQLite) RateCheck(ctx context.Context, scope string, limit, windowSec int) (bool, error) {
	if windowSec <= 0 {
		windowSec = 60
	}
	window := time.Now().Unix() / int64(windowSec)
	var count int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO rate_windows(scope,window_start,count) VALUES(?,?,1)
		 ON CONFLICT(scope,window_start) DO UPDATE SET count=count+1
		 RETURNING count`, scope, window).Scan(&count)
	if err != nil {
		return false, err
	}
	// Sweep dead windows at most once a minute — the table stays tiny.
	if m := window; s.lastRateSweep.Load() != m {
		s.lastRateSweep.Store(m)
		_, _ = s.db.ExecContext(context.Background(),
			`DELETE FROM rate_windows WHERE window_start < ?`, window-2)
	}
	return count <= int64(limit), nil
}

// SweepFinished drops terminal jobs past the cutoff along with their pages.
func (s *SQLite) SweepFinished(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM job_pages WHERE job_id IN
		 (SELECT id FROM jobs WHERE status IN ('done','failed','cancelled') AND updated_at < ?)`,
		cutoff); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM jobs WHERE status IN ('done','failed','cancelled') AND updated_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// affected folds an Exec result into "did it change a row".
func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// fenced maps a fenced write that matched no row to ErrLeaseLost.
func fenced(res sql.Result, err error) error {
	ok, err := affected(res, err)
	if err == nil && !ok {
		return ErrLeaseLost
	}
	return err
}

var _ Store = (*SQLite)(nil)
