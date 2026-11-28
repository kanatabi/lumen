package queue

import (
	"context"
	"time"

	"github.com/riverqueue/river"

	"github.com/kanatabi/lumen/internal/obs"
)

// financePeriodArgs is the daily finance tick. The arg is deliberately
// empty: the worker reads current plan truth at run time, so retries and
// restarts converge.
type financePeriodArgs struct{}

func (financePeriodArgs) Kind() string { return "finance.period_tick" }

type financePeriodWorker struct {
	river.WorkerDefaults[financePeriodArgs]
	tick FinanceTicker
}

func (w *financePeriodWorker) Work(ctx context.Context, job *river.Job[financePeriodArgs]) (err error) {
	logger := jobLogger(job)
	started := time.Now()
	defer func() { obs.ObserveJob(job.Kind, started, err) }()
	created, err := w.tick.Tick(ctx)
	if err != nil {
		logger.Error("finance.period_tick.failed", "err", err)
		return err
	}
	logger.Info("finance.period_tick.done", "created", created)
	return nil
}

// financePeriodJob runs once a day at 23:55 Asia/Jakarta (the estate's
// default). RunOnStart is the restart hedge: a leader elected after 23:55
// still runs the tick once, and every ensure is idempotent.
func financePeriodJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		dailyAt{hour: 23, minute: 55, loc: jakarta()},
		func() (river.JobArgs, *river.InsertOpts) { return financePeriodArgs{}, nil },
		&river.PeriodicJobOpts{ID: "finance.period_tick", RunOnStart: true},
	)
}

func jakarta() *time.Location {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		return time.UTC
	}
	return loc
}

type dailyAt struct {
	hour, minute int
	loc          *time.Location
}

func (d dailyAt) Next(current time.Time) time.Time {
	local := current.In(d.loc)
	next := time.Date(local.Year(), local.Month(), local.Day(), d.hour, d.minute, 0, 0, d.loc)
	if !next.After(local) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}
