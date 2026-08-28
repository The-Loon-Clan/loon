package schedule

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"time"
)

// IntervalOverride, when installed by the host, is consulted before
// every inter-tick sleep so an admin-configured interval override
// takes effect on the next cycle without a restart. Return def when
// no override exists. Nil (the default) means def is always used.
var IntervalOverride func(ctx context.Context, jobName string, def time.Duration) time.Duration

// PanicSink, when installed by the host, receives the recovered
// panic from a job tick so it can be persisted (error_logs table or
// similar). The job's own SetError/SetIdle bookkeeping happens
// regardless. Nil (the default) falls back to log.Printf.
var PanicSink func(ctx context.Context, jobName string, err error)

// LoopHooks carries per-call overrides for one ServiceLoop. Nil
// fields fall back to the package-level IntervalOverride/PanicSink
// hooks. Hosts that thread a per-service store through their loops
// use this; hosts with one global store just install the package
// hooks once.
type LoopHooks struct {
	Interval func(ctx context.Context, jobName string, def time.Duration) time.Duration
	OnPanic  func(ctx context.Context, jobName string, err error)
}

// ServiceLoop runs tickFn repeatedly with the configured interval,
// after an initial startup delay. Off-peak gating is applied
// automatically: if the job is flagged OffPeak and the OffPeakGate
// returns false (site is busy), the tick is skipped and a log line
// is emitted. Manual triggers from admin pages go through SetTrigger
// directly and bypass the gate.
//
// Honors ctx.Done() — when the root context cancels (SIGTERM), both
// the boot delay and the inter-tick sleep are interrupted and the
// loop returns. tickFn must also respect ctx for a tick that's
// mid-flight to be cut short; jobs that use JobInfo.RunContext()+
// SetRunning() are drained by the host's shutdown wait, so
// ServiceLoop's role is to stop scheduling NEW ticks once shutdown
// begins.
//
// Runs inline — callers launch it with `go`:
//
//	go schedule.ServiceLoop(ctx, s.job,
//	    5*time.Minute,                              // boot delay
//	    time.Duration(myIntervalMin)*time.Minute,   // default interval
//	    s.run)
func ServiceLoop(ctx context.Context, job *JobInfo, initialDelay, defaultInterval time.Duration, tickFn func(context.Context), hooks ...LoopHooks) {
	var h LoopHooks
	if len(hooks) > 0 {
		h = hooks[0]
	}
	// Record the cadence on the job so /admin/jobs can show it. The registry
	// renders IntervalMin and nothing was setting it from here, so every
	// loop-driven job displayed "—" unless its plugin happened to assign the
	// field by hand — which meant the number was duplicated at both ends and
	// usually only correct at one. An explicit assignment still wins.
	if job != nil && job.IntervalMin == 0 && defaultInterval > 0 {
		job.IntervalMin = int(defaultInterval / time.Minute)
	}
	// Publish the first run time BEFORE sleeping it out. Without this a job
	// spends its whole boot delay — an hour for some — reporting idle with a
	// zero next_run and run_count 0, which reads exactly like a job nobody
	// scheduled. See AnnounceNextRun.
	job.AnnounceNextRun(time.Now().Add(initialDelay))
	if !SleepCtx(ctx, initialDelay) {
		return
	}
	for {
		if job.IsPaused() {
			// Central pause gate: services double-check IsPaused inside long
			// ticks, but skipping here makes the /admin jobs Pause button work
			// for EVERY loop-driven job, not just the ones that remembered to.
			job.Log("Skipped: paused by admin")
		} else if job.OffPeak && !OffPeakGate() {
			job.Log("Skipped: site is busy (off-peak gate)")
		} else if job.Writes && !WriteGate() {
			// Read-only gate. Ahead of the tick rather than inside it, for the
			// same reason the pause gate is: it then covers EVERY loop-driven
			// job that declared MarkWrites, including the ones whose authors
			// never heard of site state. A background writer during a migration
			// that copies from a live database is the failure that leaves no
			// trace — the dump's snapshot is taken at its start, so anything
			// committed afterwards is lost at cutover with nothing logged.
			job.Log("Skipped: site is read-only (write gate)")
		} else {
			runTickProtected(ctx, job, tickFn, h.OnPanic)
		}
		interval := effectiveInterval(ctx, job.Name, defaultInterval, h.Interval)
		// Announce again with the interval the loop is ACTUALLY about to sleep.
		// Tick functions set their own next_run from their own idea of the
		// cadence, which drifts from the loop's whenever an operator overrides
		// the interval — so the displayed time was a guess by the one component
		// that does not decide it.
		job.AnnounceNextRun(time.Now().Add(interval))
		if !SleepCtx(ctx, interval) {
			return
		}
	}
}

// effectiveInterval resolves the sleep for the next cycle: per-call
// hook → package hook → the default.
func effectiveInterval(ctx context.Context, jobName string, def time.Duration, override func(context.Context, string, time.Duration) time.Duration) time.Duration {
	if override != nil {
		return override(ctx, jobName, def)
	}
	if IntervalOverride != nil {
		return IntervalOverride(ctx, jobName, def)
	}
	return def
}

// runTickProtected wraps the user's tickFn in a recover() so a panic
// in one tick doesn't kill the ServiceLoop goroutine (which would
// silently stop every subsequent tick). The panic is logged to the
// job's error stream + reported via the panic sink so it can reach a
// persistent error log, then the loop continues with its normal
// sleep and tries again next interval.
func runTickProtected(ctx context.Context, job *JobInfo, tickFn func(context.Context), onPanic func(context.Context, string, error)) {
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("panic: %v\n%s", r, debug.Stack())
			job.SetError(msg)
			err := fmt.Errorf("panic: %v", r)
			switch {
			case onPanic != nil:
				onPanic(ctx, job.Name, err)
			case PanicSink != nil:
				PanicSink(ctx, job.Name, err)
			default:
				log.Printf("service-loop/%s: %v", job.Name, err)
			}
			// SetIdle so the status pill doesn't get stuck on Running
			// after a panic. Next-run scheduling stays with the loop —
			// so PRESERVE whatever was advertised rather than stamping
			// now(), which is not a next run, it is the instant of the
			// failure.
			//
			// It made no difference while this ran only under the loop,
			// which re-announces the real next run the moment this
			// returns. SetTriggerAsync now routes MANUAL runs through
			// here too, and there is no loop behind those: a trigger-only
			// job that panicked was left advertising the panic instant as
			// its next run, permanently.
			job.SetIdle(job.NextRunAt())
		}
	}()
	tickFn(ctx)
}

// SleepCtx sleeps for d or returns early if ctx is cancelled. Returns
// true if the full duration elapsed, false if the context cancelled.
// Exported for bespoke service loops (multi-phase scrapers, backoff
// loops) that manage their own cadence but still need cancellation-
// aware sleeps.
func SleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
