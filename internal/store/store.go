// Package store is the seam between webx's two editions: the lite CLI's
// embedded SQLite and the server's Postgres backend implement the same
// interfaces, so everything above them — routes, crawl engine, extraction —
// is identical code.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Job is one async unit of work (crawl, batch, research, extract, agent —
// the same lifecycle carries them all).
type Job struct {
	ID        string          `json:"id"`
	OwnerID   string          `json:"owner_id,omitempty"` // submitting API key id ("" = unauthenticated)
	Kind      string          `json:"kind"`               // "crawl" | "batch" | "research" | "extract" | "agent"
	Status    Status          `json:"status"`             // queued|running|done|failed|cancelled
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	Total     int             `json:"total"` // expected units (e.g. crawl limit)
	Done      int             `json:"done"`  // completed units
	Params    json.RawMessage `json:"params"`
	Error     string          `json:"error,omitempty"`
	// Result carries the job's primary payload for single-artifact kinds
	// (research report, agent answer) — pages still hold per-URL output.
	Result string `json:"result,omitempty"`
	// IdemKey is the caller's Idempotency-Key, unique per (owner, kind).
	IdemKey string `json:"-"`
	// Token is the fencing token of the current claim: it increases on every
	// ClaimJob, and the runner's writes (heartbeat, pages, terminal state)
	// are conditional on it, so a worker whose lease lapsed and whose job was
	// reclaimed can no longer touch it. 0 = never claimed.
	Token int64 `json:"-"`
}

// AnyOwner is the owner filter matching every job — for admins and the
// worker loop. Key ids are hex (or "env"), so it can never collide.
const AnyOwner = "*"

// Status is a job's lifecycle position.
type Status string

const (
	Queued    Status = "queued"
	Running   Status = "running"
	Completed Status = "done"
	Failed    Status = "failed"
	Cancelled Status = "cancelled"
)

// JobPage is one fetched page attached to a job.
type JobPage struct {
	ID        int64           `json:"-"` // monotonic keyset cursor
	URL       string          `json:"url"`
	Title     string          `json:"title,omitempty"`
	Body      string          `json:"body,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"` // relevance, depth, final_url, error…
	CreatedAt time.Time       `json:"created_at"`
}

// Store is the durable interface both editions share.
type Store interface {
	// Job lifecycle. The *For variants are tenant-scoped: owner is a key id
	// or AnyOwner. The unscoped getters are for trusted internal callers.
	CreateJob(ctx context.Context, j *Job) error
	GetJob(ctx context.Context, id string) (*Job, error)
	GetJobFor(ctx context.Context, owner, id string) (*Job, error)
	ListJobs(ctx context.Context, limit int) ([]*Job, error)
	ListJobsFor(ctx context.Context, owner string, limit int) ([]*Job, error)
	// JobByIdem finds a job by Idempotency-Key within one owner and kind;
	// (nil, nil) when none exists.
	JobByIdem(ctx context.Context, owner, kind, key string) (*Job, error)
	// UpdateJob is an atomic read-modify-write (one transaction). Runner
	// code uses the targeted updates below; this serves admin tooling.
	UpdateJob(ctx context.Context, id string, mutate func(*Job)) error
	// Transition moves a queued/running job to a terminal status. It reports
	// false when the job had already left those states (e.g. cancelled), so
	// a late finish can never overwrite a cancel.
	Transition(ctx context.Context, id string, to Status, errMsg string) (bool, error)
	// Fenced runner writes. token is Job.Token from ClaimJob; a write from a
	// superseded claim fails with ErrLeaseLost (Heartbeat/Finish report false).
	SetTotal(ctx context.Context, id string, token int64, total int) error
	SetResult(ctx context.Context, id string, token int64, result string) error
	// Finish is Transition for the claim holder: it additionally requires the
	// token to be current, so a stale worker cannot clobber a reclaimed job.
	Finish(ctx context.Context, id string, token int64, to Status, errMsg string) (bool, error)
	// ClaimJob atomically moves one queued job — or a running job whose
	// lease expired — to running under a fresh lease. SKIP LOCKED where the
	// backend supports it (pg), an immediate transaction in SQLite.
	ClaimJob(ctx context.Context, lease time.Duration) (*Job, error)
	// Heartbeat extends a running job's lease; false means the job is no
	// longer running or the token is stale (cancelled, finished or reclaimed).
	Heartbeat(ctx context.Context, id string, token int64, lease time.Duration) (bool, error)
	// Requeue returns a running job to the queue and discards its partial
	// pages (the runner restarts from scratch) — the shutdown handoff.
	Requeue(ctx context.Context, id string, token int64) error
	// Job output
	PutPage(ctx context.Context, jobID string, token int64, p JobPage) error
	// Pages is offset-paginated (back-compat); PagesAfter is keyset — rows
	// with id > after — so deep pages cost the same as the first.
	Pages(ctx context.Context, jobID string, limit, offset int) ([]JobPage, error)
	PagesAfter(ctx context.Context, jobID string, after int64, limit int) ([]JobPage, error)
	// RateCheck atomically counts one request for scope inside the current
	// window and reports whether it fits under limit — the shared,
	// multi-replica rate check (approximate: fixed windows, not a sliding
	// log). Implementations must be atomic under concurrent calls.
	RateCheck(ctx context.Context, scope string, limit, windowSec int) (bool, error)
	// SweepFinished deletes terminal jobs (done/failed/cancelled) whose
	// updated_at is older than the cutoff, plus their pages — retention for
	// the jobs store, which otherwise grows without bound. Queued/running
	// jobs are never touched. Returns the number of jobs removed.
	SweepFinished(ctx context.Context, olderThan time.Duration) (int64, error)
	// Billing — keys, metering, schedules, audit (billing.go)
	Billing
	Close() error
}

// ErrNoJob is returned by ClaimJob when the queue is empty.
var ErrNoJob = errors.New("store: no queued job")

// ErrContended reports an Update* that kept losing to concurrent writers.
var ErrContended = errors.New("store: concurrent update, retry")

// casAttempts bounds the read-mutate-compare-and-swap loops in Update*.
const casAttempts = 5

// ErrLeaseLost is returned by fenced writes whose token is no longer the
// job's current claim.
var ErrLeaseLost = errors.New("store: job lease lost")

// NewID returns a 128-bit random hex id — unguessable and collision-free.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("store: crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
