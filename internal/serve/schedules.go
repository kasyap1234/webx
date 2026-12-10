package serve

// schedules.go — recurring jobs. Schedules are an admin surface (they spend
// the deployment's fetch budget unattended), their params pass the target
// policy at create/patch and again at fire time, and firing is claimed with
// a conditional UPDATE so any number of replicas fire each run exactly once.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/kasyap1234/webx/internal/cron"
	"github.com/kasyap1234/webx/internal/store"
)

const (
	schedulerTick = 30 * time.Second
	// sweepEvery runs job retention on the first tick and then hourly.
	sweepEvery = int(time.Hour / schedulerTick)
)

var errNeverFires = errors.New("cron expression never fires")

// nextRun is the first firing after now, or errNeverFires for an impossible
// date (e.g. "0 0 31 2 *") — which would otherwise hot-loop forever.
func nextRun(expr, tz string, now time.Time) (time.Time, error) {
	cs, err := cron.Parse(expr, tz)
	if err != nil {
		return time.Time{}, err
	}
	next := cs.Next(now)
	if next.IsZero() {
		return time.Time{}, errNeverFires
	}
	return next, nil
}

// manageSchedules gates the whole schedules surface behind the admin role.
func (s *Server) manageSchedules(w http.ResponseWriter, r *http.Request) bool {
	if !s.needStore(w) {
		return false
	}
	if !s.canManage(r) {
		writeErr(w, http.StatusForbidden, "schedule management needs an admin key")
		return false
	}
	return true
}

// POST /schedules {name, cron, timezone?, action:"crawl"|"batch", params{},
// webhook_url?} — recurring jobs through the same job pipeline.
func (s *Server) schedulesCreate(w http.ResponseWriter, r *http.Request) {
	if !s.manageSchedules(w, r) {
		return
	}
	var req struct {
		Name     string          `json:"name"`
		Cron     string          `json:"cron"`
		Timezone string          `json:"timezone"`
		Action   string          `json:"action"`
		Params   json.RawMessage `json:"params"`
		Webhook  string          `json:"webhook_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cron == "" {
		writeErr(w, http.StatusBadRequest, `body must be JSON {cron:"* * * * *", action:"crawl", params:{...}}`)
		return
	}
	if req.Action != "crawl" && req.Action != "batch" {
		writeErr(w, http.StatusBadRequest, `action must be "crawl" or "batch"`)
		return
	}
	next, err := nextRun(req.Cron, req.Timezone, time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Action == "batch" {
		// Same session-name rules as POST /batch: the name later becomes a
		// cookie-jar path component.
		var bp struct {
			Options scrapeReq `json:"options"`
		}
		if json.Unmarshal(req.Params, &bp) == nil {
			if err := bp.Options.validateSessions(); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}
	if len(req.Params) == 0 {
		req.Params = json.RawMessage(`{}`)
	}
	if err := s.vetJobParams(r.Context(), req.Action, req.Params, req.Webhook); err != nil {
		writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
		return
	}
	sc := &store.Schedule{
		ID: store.NewID(), OwnerID: ownerID(r), Name: req.Name, Cron: req.Cron,
		Timezone: req.Timezone, Action: req.Action, Params: req.Params,
		Webhook: req.Webhook, Enabled: true, NextRun: next,
	}
	if err := s.store.CreateSchedule(r.Context(), sc); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": sc})
}

func (s *Server) schedulesList(w http.ResponseWriter, r *http.Request) {
	if !s.manageSchedules(w, r) {
		return
	}
	all, err := s.store.ListSchedules(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true, "data": all})
}

func (s *Server) schedulesPatch(w http.ResponseWriter, r *http.Request) {
	if !s.manageSchedules(w, r) {
		return
	}
	var req struct {
		Enabled  *bool   `json:"enabled"`
		Cron     *string `json:"cron"`
		Timezone *string `json:"timezone"`
		Name     *string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "body must be JSON")
		return
	}
	id := r.PathValue("id")
	sc, err := s.store.GetSchedule(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Apply the patch to a copy, then validate the result as a whole: the
	// stored timezone is honoured unless the patch changes it.
	if req.Enabled != nil {
		sc.Enabled = *req.Enabled
	}
	if req.Cron != nil {
		sc.Cron = *req.Cron
	}
	if req.Timezone != nil {
		sc.Timezone = *req.Timezone
	}
	if req.Name != nil {
		sc.Name = *req.Name
	}
	rescheduled := req.Cron != nil || req.Timezone != nil
	// next stays zero unless the patch moves the schedule: writing back the
	// NextRun read above would undo a tick the scheduler fired meanwhile.
	var next time.Time
	setNext := rescheduled || (req.Enabled != nil && sc.Enabled)
	if setNext {
		if next, err = nextRun(sc.Cron, sc.Timezone, time.Now()); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if sc.Enabled {
		if err := s.vetJobParams(r.Context(), sc.Action, sc.Params, sc.Webhook); err != nil {
			writeErr(w, http.StatusForbidden, "target refused: "+err.Error())
			return
		}
	}
	err = s.store.UpdateSchedule(r.Context(), id, func(u *store.Schedule) {
		u.Enabled, u.Cron, u.Timezone, u.Name = sc.Enabled, sc.Cron, sc.Timezone, sc.Name
		if setNext {
			u.NextRun = next
		}
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	writeJSON(w, map[string]any{"success": true})
}

func (s *Server) schedulesDelete(w http.ResponseWriter, r *http.Request) {
	if !s.manageSchedules(w, r) {
		return
	}
	if err := s.store.DeleteSchedule(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"success": true})
}

// RunScheduler fires due schedules until ctx cancels — each tick enqueues
// the schedule's action as a normal job so retries/cancel/pages reuse the
// whole pipeline. It also runs job retention.
func (s *Server) RunScheduler(ctx context.Context) {
	if s.store == nil {
		return
	}
	ttl := s.opts.JobTTL
	tick := time.NewTicker(schedulerTick)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			s.fireDue(ctx, now)
			if ttl > 0 && n%sweepEvery == 0 {
				if removed, err := s.store.SweepFinished(ctx, ttl); err == nil && removed > 0 {
					slog.Info("webx scheduler: swept old jobs", "removed", removed, "older_than", ttl)
				}
			}
		}
	}
}

func (s *Server) fireDue(ctx context.Context, now time.Time) {
	all, err := s.store.ListSchedules(ctx)
	if err != nil {
		slog.Warn("webx scheduler: list failed", "err", err)
		return
	}
	for _, sc := range all {
		if sc.Enabled && !sc.NextRun.After(now) {
			s.fire(ctx, sc, now)
		}
	}
}

// fire claims one due schedule and enqueues its job. The claim is a
// compare-and-swap on next_run, so only one replica wins each firing; a
// schedule that can no longer compute a next run is disabled, never retried
// in a hot loop.
func (s *Server) fire(ctx context.Context, sc *store.Schedule, now time.Time) {
	next, err := nextRun(sc.Cron, sc.Timezone, now)
	if err != nil {
		slog.Warn("webx scheduler: disabling schedule", "schedule", sc.ID, "err", err)
		_ = s.store.UpdateSchedule(ctx, sc.ID, func(u *store.Schedule) { u.Enabled = false })
		return
	}
	if won, err := s.store.ClaimSchedule(ctx, sc.ID, sc.NextRun, next, now); err != nil || !won {
		return
	}
	params := scheduleParams(sc)
	if err := s.vetJobParams(ctx, sc.Action, params, sc.Webhook); err != nil {
		slog.Warn("webx scheduler: target refused at fire time", "schedule", sc.ID, "err", err)
		return
	}
	job := &store.Job{
		ID: store.NewID(), OwnerID: sc.OwnerID, Kind: sc.Action,
		Params: params, Total: jobTotal(sc.Action, params),
	}
	if err := s.store.CreateJob(ctx, job); err != nil {
		slog.Warn("webx scheduler: create job failed", "schedule", sc.ID, "err", err)
		return
	}
	slog.Info("webx scheduler: fired",
		"name", sc.Name, "schedule", sc.ID, "job", job.ID, "next", next.Format(time.RFC3339))
}

// scheduleParams merges the schedule's webhook into its action params.
func scheduleParams(sc *store.Schedule) json.RawMessage {
	if sc.Webhook == "" {
		return sc.Params
	}
	var p map[string]any
	if json.Unmarshal(sc.Params, &p) != nil || p == nil {
		return sc.Params
	}
	p["webhook_url"] = sc.Webhook
	out, err := json.Marshal(p)
	if err != nil {
		return sc.Params
	}
	return out
}

// jobTotal is the expected unit count for progress: a crawl's limit, a
// batch's url count.
func jobTotal(kind string, params json.RawMessage) int {
	var p struct {
		Limit int      `json:"limit"`
		URLs  []string `json:"urls"`
	}
	_ = json.Unmarshal(params, &p)
	if kind == "batch" {
		return len(p.URLs)
	}
	return p.Limit
}
