// Package worker is the long-running FSCS job loop: MIMIT imports, comparison
// rebuilds and exports. OpenStreetMap data is kept up to date by the separate
// OSM updater; this loop only registers the feed it needs and rebuilds the
// comparison when it changes.
//
// There is no cron: every job's "last run" lives in the database, so after a
// reboot or a long offline period the loop sees what is overdue and catches up
// immediately. Each job commits its data and its checkpoint in one
// transaction, so it can be killed at any moment and simply runs again.
package worker

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giopera/fuel-viewer/backend/internal/config"
	"github.com/giopera/fuel-viewer/backend/internal/conflate"
	"github.com/giopera/fuel-viewer/backend/internal/db"
	"github.com/giopera/fuel-viewer/backend/internal/export"
	"github.com/giopera/fuel-viewer/backend/internal/mimit"
	"github.com/giopera/fuel-viewer/backend/internal/osmfeed"
	"github.com/giopera/fuel-viewer/backend/internal/pyval"
	"github.com/giopera/fuel-viewer/backend/internal/street"
	"github.com/giopera/fuel-viewer/backend/internal/town"
)

// Backoff delays a failing job: 60 s, 120 s, ... up to an hour.
type Backoff struct {
	until map[string]time.Time
	delay map[string]time.Duration
}

func NewBackoff() *Backoff {
	return &Backoff{until: map[string]time.Time{}, delay: map[string]time.Duration{}}
}

func (b *Backoff) Ready(job string) bool { return !time.Now().Before(b.until[job]) }

func (b *Backoff) Fail(job string) {
	d, ok := b.delay[job]
	if !ok {
		d = 30 * time.Second
	}
	d = min(d*2, time.Hour)
	b.delay[job] = d
	b.until[job] = time.Now().Add(d)
	slog.Info("retry later", "job", job, "in", d)
}

func (b *Backoff) OK(job string) {
	delete(b.delay, job)
	delete(b.until, job)
}

// age returns how long ago an ISO timestamp was (infinite if missing or invalid).
func age(v any) time.Duration {
	s, ok := v.(string)
	if !ok || s == "" {
		return time.Duration(math.MaxInt64)
	}
	t, err := pyval.ParseIso(s)
	if err != nil {
		return time.Duration(math.MaxInt64)
	}
	return time.Since(t)
}

// Worker runs the job loop.
type Worker struct {
	cfg     *config.Config
	pool    *pgxpool.Pool
	backoff *Backoff
}

func New(cfg *config.Config, pool *pgxpool.Pool) *Worker {
	return &Worker{cfg: cfg, pool: pool, backoff: NewBackoff()}
}

// runJob runs fn unless the job is backing off; it records or clears the
// job's error in kv_state. It returns true when fn succeeded.
func (w *Worker) runJob(ctx context.Context, name string, fn func() error) bool {
	if !w.backoff.Ready(name) || ctx.Err() != nil {
		return false
	}
	err := fn()
	if err == nil {
		w.backoff.OK(name)
		if err := db.DeleteState(ctx, w.pool, "error."+name); err != nil {
			slog.Warn("clearing job error", "job", name, "err", err)
		}
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	slog.Error("job failed", "job", name, "err", err)
	// The database itself may be the problem: ignore a failure here.
	_ = db.SetState(ctx, w.pool, "error."+name, map[string]any{"error": err.Error(), "at": pyval.IsoNow()})
	w.backoff.Fail(name)
	return false
}

// due reports whether the epoch timestamp at key is older than interval seconds.
func (w *Worker) due(ctx context.Context, key string, interval int) (bool, error) {
	last, ok, err := db.GetFloat(ctx, w.pool, key)
	if err != nil {
		return false, err
	}
	return !ok || pyval.Epoch()-last >= float64(interval), nil
}

// Step runs whatever is due.
func (w *Worker) Step(ctx context.Context) error {
	cfg := w.cfg
	// OSM: register the feed with the updater (idempotent), then follow its
	// data_version. If the updater's API is down the feed keeps working, as
	// long as the subscription already exists in the database.
	due, err := w.due(ctx, "osm.feed.registered_at", cfg.FeedRegisterInterval)
	if err != nil {
		return err
	}
	if due {
		if w.runJob(ctx, "osm_feed", func() error { _, err := osmfeed.Register(ctx, cfg); return err }) {
			if _, err := osmfeed.EnsureView(ctx, cfg, w.pool); err != nil {
				return err
			}
			if err := db.SetState(ctx, w.pool, "osm.feed.registered_at", pyval.Epoch()); err != nil {
				return err
			}
		}
	}
	feedStatus := ""
	w.runJob(ctx, "osm_sync", func() error {
		var err error
		feedStatus, err = osmfeed.Sync(ctx, cfg, w.pool)
		return err
	})

	// MIMIT: the files are published once a day (in the morning); check
	// every MIMITCheckInterval and import only a new extraction.
	due, err = w.due(ctx, "mimit.checked_at", cfg.MIMITCheckInterval)
	if err != nil {
		return err
	}
	if due && w.runJob(ctx, "mimit", func() error { _, err := mimit.Run(ctx, cfg, w.pool, false); return err }) {
		if err := db.SetState(ctx, w.pool, "mimit.checked_at", pyval.Epoch()); err != nil {
			return err
		}
	}

	// Street names: ask the updater about the streets around new or moved
	// stations (one read of its extract), at most every StreetCheckInterval.
	if cfg.StreetLookup && feedStatus == "ready" {
		due, err := w.due(ctx, "streets.checked_at", cfg.StreetCheckInterval)
		if err != nil {
			return err
		}
		if due && w.runJob(ctx, "streets", func() error { _, err := street.Run(ctx, cfg, w.pool); return err }) {
			if err := db.SetState(ctx, w.pool, "streets.checked_at", pyval.Epoch()); err != nil {
				return err
			}
		}
	}

	if cfg.TownMarginM > 0 {
		if err := w.towns(ctx); err != nil {
			return err
		}
	}

	var dirty any
	isDirty, err := db.GetState(ctx, w.pool, "conflation.dirty", &dirty)
	if err != nil {
		return err
	}
	cstate, err := db.GetMap(ctx, w.pool, "conflation")
	if err != nil {
		return err
	}
	model, _ := pyval.Float(cstate["model"])
	staleModel := cstate["model"] == nil || int(model) != conflate.ModelVersion
	exportFailed, err := db.GetStateRaw(ctx, w.pool, "error.export")
	if err != nil {
		return err
	}
	switch {
	case feedStatus != "ready":
		// no comparison against partial OSM data
	case staleModel || (isDirty && pyval.Truthy(dirty) && age(cstate["built_at"]) >= time.Duration(cfg.ConflateMinInterval)*time.Second):
		if w.runJob(ctx, "conflation", func() error { _, err := conflate.Run(ctx, cfg, w.pool); return err }) {
			w.runJob(ctx, "export", func() error { _, err := export.Run(ctx, cfg, w.pool); return err })
		}
	case exportFailed != nil && string(exportFailed) != "null":
		// A failed export is retried (with backoff) even if nothing changed,
		// so an update that fixes it takes effect without waiting for new data.
		w.runJob(ctx, "export", func() error { _, err := export.Run(ctx, cfg, w.pool); return err })
	}

	return db.SetState(ctx, w.pool, "updater.heartbeat", pyval.IsoNow())
}

// towns keeps the check of the MIMIT positions against the municipal borders:
// after every import and once a day (the borders hardly change). Until the
// borders are there the comparison goes on without it.
func (w *Worker) towns(ctx context.Context) error {
	due, err := w.due(ctx, "towns.registered_at", w.cfg.FeedRegisterInterval)
	if err != nil {
		return err
	}
	if due && w.runJob(ctx, "towns_feed", func() error { _, err := osmfeed.RegisterTowns(ctx, w.cfg); return err }) {
		if err := db.SetState(ctx, w.pool, "towns.registered_at", pyval.Epoch()); err != nil {
			return err
		}
	}
	state, err := db.GetMap(ctx, w.pool, "towns")
	if err != nil {
		return err
	}
	imported, err := db.GetMap(ctx, w.pool, "mimit")
	if err != nil {
		return err
	}
	since := age(state["at"])
	if since < time.Duration(w.cfg.TownCheckInterval)*time.Second && since <= age(imported["imported_at"]) {
		return nil
	}
	w.runJob(ctx, "towns", func() error {
		ready, err := osmfeed.TownsReady(ctx, w.cfg, w.pool)
		if err != nil || !ready {
			return err
		}
		_, err = town.Run(ctx, w.cfg, w.pool)
		return err
	})
	return nil
}

// Loop runs Step every 15 seconds until ctx is cancelled. Database errors are
// logged and retried; the pool reconnects by itself.
func (w *Worker) Loop(ctx context.Context, once bool) {
	slog.Info("worker started")
	for ctx.Err() == nil {
		if err := w.Step(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("worker step failed (database?), retrying", "err", err)
		}
		if once {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second):
		}
	}
	slog.Info("worker stopped")
}
