// Package queue is the async indexing pipeline (lumen §4's serving-model
// ruling): river (Postgres tables — jobs commit in the SAME transaction as
// the data they describe, so "row written but index job lost" is
// structurally impossible and no Redis joins the budget). Jobs carry IDS
// only; the worker re-reads current truth at run time, so retries converge
// and a vanished/soft-deleted row deletes its doc — the index reconciles
// toward Postgres, never away from it.
//
// One file per job type (owner structure ruling): each index_*.go owns its
// args, worker, and verbs; util.go owns what is genuinely shared.
package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/kanatabi/lumen/internal/httpx"
	"github.com/kanatabi/lumen/internal/search"
)

// Store + Engine: the small seams the workers depend on (testable workers,
// honest interfaces — truth and index, respectively).
type Store interface {
	PostDocByID(ctx context.Context, id int64) (search.PostDoc, bool, error)
	PhotoDocByID(ctx context.Context, id int64) (search.PhotoDoc, bool, error)
	TagDocByID(ctx context.Context, id int64) (search.TagDoc, bool, error)
}

type Engine interface {
	IndexPosts(ctx context.Context, docs []search.PostDoc) error
	DeletePosts(ctx context.Context, ids []int64) error
	IndexPhotos(ctx context.Context, docs []search.PhotoDoc) error
	DeletePhotos(ctx context.Context, ids []int64) error
	IndexTags(ctx context.Context, docs []search.TagDoc) error
	DeleteTags(ctx context.Context, ids []int64) error
}

// Client wraps the river client over the SAME pgxpool as everything else —
// one DB, one truth, jobs included.
type Client struct {
	rc   *river.Client[pgx.Tx]
	pool *pgxpool.Pool
}

// FinanceTicker is the finance app's daily seam. The queue package defines
// the one method it needs; the composition root passes the module instance,
// so queue never imports the finance package.
type FinanceTicker interface {
	Tick(ctx context.Context) (int, error)
}

// Options are the composition-root hooks. Zero Options is the index-only
// client (the existing behavior).
type Options struct {
	FinanceTick FinanceTicker
}

func New(ctx context.Context, pool *pgxpool.Pool, store Store, eng Engine) (*Client, error) {
	return NewWithOptions(ctx, pool, store, eng, Options{})
}

func NewWithOptions(ctx context.Context, pool *pgxpool.Pool, store Store, eng Engine, opts Options) (*Client, error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &indexPostWorker{store: store, engine: eng})
	river.AddWorker(workers, &indexPhotoWorker{store: store, engine: eng})
	river.AddWorker(workers, &indexTagWorker{store: store, engine: eng})
	periodicJobs := []*river.PeriodicJob{}
	if opts.FinanceTick != nil {
		river.AddWorker(workers, &financePeriodWorker{tick: opts.FinanceTick})
		periodicJobs = append(periodicJobs, financePeriodJob())
	}

	rc, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 4}},
		Workers:      workers,
		PeriodicJobs: periodicJobs,
	})
	if err != nil {
		return nil, fmt.Errorf("river client: %w", err)
	}
	return &Client{rc: rc, pool: pool}, nil
}

func (c *Client) Start(ctx context.Context) error { return c.rc.Start(ctx) }
func (c *Client) Stop(ctx context.Context) error  { return c.rc.Stop(ctx) }

// MigrateUp applies river's own schema through its embedded migrator — the
// queue tables are river's to own; we only invoke it.
func MigrateUp(ctx context.Context, pool *pgxpool.Pool) error {
	driver := riverpgxv5.New(pool)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		return err
	}
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	return err
}

// pendingUniqueness: burst of edits to one row coalesce to one job —
// idempotent work needs no queue spam. river validates the full
// non-terminal state set at insert (learned from its own error).
func pendingUniqueness() river.UniqueOpts {
	return river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateScheduled,
		rivertype.JobStateRunning, rivertype.JobStateRetryable,
		rivertype.JobStatePending,
	}}
}

// insertOpts: uniqueness + the CORRELATION metadata — the creating HTTP
// request's id rides the job (NOT in the args: ByArgs uniqueness must keep
// coalescing an edit-burst regardless of who called). The worker's logs
// carry job_id + request_id, so a worker line greps back to the exact
// request that spawned it (the observability amendment, 2026-11-15).
func insertOpts(ctx context.Context) *river.InsertOpts {
	meta, _ := json.Marshal(map[string]string{"request_id": httpx.RequestIDFromCtx(ctx)})
	return &river.InsertOpts{
		UniqueOpts: pendingUniqueness(),
		Metadata:   meta,
	}
}

// Drain blocks until no job remains in a non-terminal state (seed, reindex,
// and the engine-tier tests settle deterministically before asserting).
func (c *Client) Drain(ctx context.Context) error {
	for {
		var n int
		if err := c.pool.QueryRow(ctx,
			`SELECT count(*) FROM river_job
			 WHERE state NOT IN ('completed','cancelled','discarded')`).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// jobLogger: the worker's correlation logger — the river job's id + the
// creating HTTP request's id (the enqueue stamped it into the metadata),
// so a worker line greps back to the request that spawned the work.
func jobLogger[T river.JobArgs](job *river.Job[T]) *slog.Logger {
	log := slog.Default().With("job_id", job.ID)
	var meta map[string]string
	if len(job.Metadata) > 0 {
		_ = json.Unmarshal(job.Metadata, &meta)
		if id, ok := meta["request_id"]; ok && id != "" {
			log = log.With("request_id", id)
		}
	}
	return log
}
