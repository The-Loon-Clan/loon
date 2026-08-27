package schedule

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A manual trigger must survive a panic exactly as a scheduled tick does.
//
// Before SetTriggerAsync, every trigger in the tree was written
// `SetTrigger(func() { go run() })` — spawning, because "Run now" must not
// block the request. That inner goroutine sat outside runTickProtected, so one
// job had two run paths with two outcomes: on its timer the panic was
// recovered and recorded, pressed by an operator it killed the process. The
// fatal path was the deliberate one.
//
// If this test ever fails by CRASHING the test binary rather than reporting a
// failure, that is precisely the bug it exists to prevent.
func TestSetTriggerAsyncSurvivesAPanic(t *testing.T) {
	r := NewRegistry()
	job := r.RegisterJob("panicky", "a job that falls over")

	// Asserted through the PanicSink rather than job.LastError, and the
	// difference is not cosmetic: runTickProtected calls SetError and then
	// SetIdle, and SetIdle CLEARS LastError (deliberately — it is what stops
	// the status pill sticking on Running). So LastError holds the panic for
	// a few microseconds and reading it is a race; the first draft of this
	// test passed alone and failed in the suite for exactly that reason. The
	// sink is where a panic durably goes.
	prev := PanicSink
	t.Cleanup(func() { PanicSink = prev })

	sunk := make(chan error, 1)
	PanicSink = func(_ context.Context, name string, err error) {
		if name == "panicky" {
			select {
			case sunk <- err:
			default:
			}
		}
	}

	job.SetTriggerAsync(func() { panic("operator pressed the button") })

	if !r.TriggerJob("panicky") {
		t.Fatal("TriggerJob refused a registered trigger")
	}

	select {
	case err := <-sunk:
		if !strings.Contains(err.Error(), "operator pressed the button") {
			t.Errorf("sink got %v, want the panic value", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the panic never reached the sink — it was not contained")
	}
}

// The work still runs OFF the caller's goroutine — the whole reason every
// call site was spawning by hand. Proved by blocking the work and checking
// TriggerJob returns anyway: a synchronous trigger would deadlock here, which
// on /admin/jobs is a request that never answers.
func TestSetTriggerAsyncDoesNotBlockTheCaller(t *testing.T) {
	r := NewRegistry()
	job := r.RegisterJob("worker", "does something slow")

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})

	job.SetTriggerAsync(func() {
		close(started)
		<-release
		close(finished)
	})

	returned := make(chan bool, 1)
	go func() { returned <- r.TriggerJob("worker") }()

	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("TriggerJob refused a registered trigger")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerJob blocked on the work — the trigger is running synchronously")
	}

	<-started
	close(release)
	<-finished
}

// A job with no trigger is still refused, unchanged.
func TestTriggerJobStillRefusesAnUnregisteredName(t *testing.T) {
	r := NewRegistry()
	if r.TriggerJob("nothing-by-that-name") {
		t.Error("TriggerJob accepted a name that was never registered")
	}
}
