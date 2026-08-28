package core

import (
	"context"
	"time"
)

// SchedulerService is the plugin-facing job scheduler. Plugins
// MUST register periodic work here rather than spawning bare
// goroutines — the host implementation wires jobs into its
// registry (admin visibility, manual triggers, off-peak gating,
// shutdown draining), and a bare goroutine bypasses all of it.
//
// This interface is self-contained by design: the previous
// version leaned on the host's concrete job machinery
// (pkg/services.JobInfo / ServiceLoop), which was the last
// app-package dependency inside the kernel — a blocker for
// extracting core into the standalone framework. The host now
// adapts its machinery to these interfaces instead.
type SchedulerService interface {
	// RegisterJob captures a new periodic job. Call during
	// Provision — registering at Start time races the admin
	// view's registry snapshot. name should be namespaced by the
	// plugin ("offers: Sweeper") since the registry is global.
	RegisterJob(name, desc string) Job

	// RunLoop runs runFn on the configured cadence, honouring
	// the host's off-peak gate, admin interval overrides, and
	// root-context cancellation. Returns immediately; the loop
	// runs on its own goroutine and exits when ctx cancels.
	RunLoop(ctx context.Context, job Job, bootDelay, defaultInterval time.Duration, runFn func(context.Context))
}

// Job is the plugin-facing handle on one registered job. Mirrors
// the host registry's lifecycle surface without exposing its
// concrete type.
type Job interface {
	// SetRunning marks the job in-flight (drives the admin view
	// and the shutdown drain wait).
	SetRunning()
	// SetIdle marks the run finished and records the next
	// expected run time.
	SetIdle(next time.Time)
	// SetError records a failed run's message.
	SetError(msg string)
	// Log appends a line to the job's admin-visible log.
	Log(format string, args ...any)
	// MarkOffPeak flags the job to skip scheduled runs while
	// site traffic is above the admin-configured threshold.
	// Returns the same Job for chained configuration.
	MarkOffPeak() Job
	// MarkWrites declares that this job MUTATES persistent state,
	// so scheduled runs are held back while the site is read-only
	// (see schedule.WriteGate). Returns the same Job for chaining.
	//
	// Declare it generously. Flagging a read-only job by mistake
	// costs a pause during a maintenance window; MISSING one costs
	// data, because a write landing during a migration's copy is
	// lost at cutover with nothing logged anywhere.
	MarkWrites() Job
	// SetTrigger installs the manual-run callback the admin
	// /admin/jobs "run now" button fires. Manual triggers bypass
	// the off-peak gate.
	//
	// The callback runs SYNCHRONOUSLY, on the goroutine that pressed
	// the button. Use it only for work that enqueues and returns;
	// anything that actually runs wants SetTriggerAsync below.
	SetTrigger(fn func())

	// SetTriggerAsync installs manual-run WORK, spawned and panic-
	// protected by the scheduler instead of by the caller.
	//
	// It exists because every trigger in this ecosystem was written
	// SetTrigger(func() { go run(ctx) }) — spawning by hand, because
	// "run now" must not block the request — and that hand-rolled
	// goroutine sits outside the loop's recover. An unrecovered panic
	// in ANY goroutine ends the process, so one job had two run paths
	// with two outcomes: recovered and recorded on its timer, fatal
	// when an operator pressed the button. The fatal one is the path
	// somebody takes deliberately, while watching.
	//
	// Pass the work itself, with no `go`. A failure then records on
	// the job and reaches the host's panic sink exactly as a scheduled
	// tick's would — nobody reading /admin/jobs should be able to tell
	// which path a failure arrived by.
	SetTriggerAsync(work func())

	// IsPaused reports whether an admin has paused this job.
	//
	// RunLoop already skips a paused job, so a loop-driven tick does
	// not need to ask. This is for the MANUAL trigger, which does not
	// go through the loop: without it, "run now" on a paused job runs
	// it, which is not what pausing means.
	IsPaused() bool
}

// SchedulerAdapter bundles the callbacks the host supplies to
// NewScheduler. RegisterJobFn wraps the host job registry;
// RunLoopFn wraps its service loop.
type SchedulerAdapter struct {
	RegisterJobFn func(name, desc string) Job
	RunLoopFn     func(ctx context.Context, job Job, bootDelay, defaultInterval time.Duration, runFn func(context.Context))
}

// NewScheduler constructs a SchedulerService from the adapter.
// Nil callbacks degrade to inert no-ops (jobs register as stubs
// and loops never run) — useful in tests; production callers
// supply both.
func NewScheduler(a SchedulerAdapter) SchedulerService { return &schedulerAdapter{a: a} }

type schedulerAdapter struct{ a SchedulerAdapter }

func (s *schedulerAdapter) RegisterJob(name, desc string) Job {
	if s.a.RegisterJobFn == nil {
		return noopJob{}
	}
	return s.a.RegisterJobFn(name, desc)
}

func (s *schedulerAdapter) RunLoop(ctx context.Context, job Job, bootDelay, defaultInterval time.Duration, runFn func(context.Context)) {
	if s.a.RunLoopFn == nil {
		return
	}
	s.a.RunLoopFn(ctx, job, bootDelay, defaultInterval, runFn)
}

// noopJob is the inert Job the nil-adapter scheduler hands out.
type noopJob struct{}

func (noopJob) SetRunning()            {}
func (noopJob) SetIdle(time.Time)      {}
func (noopJob) SetError(string)        {}
func (noopJob) Log(string, ...any)     {}
func (noopJob) MarkOffPeak() Job       { return noopJob{} }
func (noopJob) MarkWrites() Job        { return noopJob{} }
func (noopJob) SetTrigger(func())      {}
func (noopJob) SetTriggerAsync(func()) {}
func (noopJob) IsPaused() bool         { return false }
