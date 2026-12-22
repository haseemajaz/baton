// Package safego runs goroutines so that a panic in one of them is recovered
// instead of taking the whole process (and every run in it) down: the panic is
// logged with its stack, reported through one hook (serve turns it into an
// alert), and the owner may clean up (a run is marked failed). A loop is
// restarted with a growing delay. Every goroutine Baton starts for real work
// goes through here; goroutines that only copy bytes need not.
package safego

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Report is what the hook gets: a panic in the goroutine called Name.
type Report struct {
	Name  string
	Value any
	// Stack is the goroutine's stack at the panic (logged in full, not sent).
	Stack []byte
}

// Message is the text of an alert: the name of the goroutine and nothing else. The panic
// value and the stack stay in the log: a value can carry anything a request or a file held
// (a path, a token in an error string), and an alert goes to Telegram.
func (r Report) Message() string {
	return r.Name + " panicked (the value and the stack are in the log)"
}

var reporter atomic.Pointer[func(Report)]

// SetReporter installs the hook called after every recovered panic (nil =
// none). It runs in the panicking goroutine and must not panic itself; a panic
// in it is swallowed.
func SetReporter(f func(Report)) {
	if f == nil {
		reporter.Store(nil)
		return
	}
	reporter.Store(&f)
}

// reportEvery bounds the hook's calls per name: a loop that panics at every
// start must not send an alert at every restart. The panic is logged each time.
const reportEvery = time.Minute

var (
	lastMu   sync.Mutex
	lastSent = map[string]time.Time{}
	now      = time.Now
)

func handle(name string, v any) {
	stack := debug.Stack()
	slog.Error("panic recovered", "goroutine", name, "panic", fmt.Sprint(v), "stack", string(stack))
	f := reporter.Load()
	if f == nil {
		return
	}
	lastMu.Lock()
	t := now()
	if last, ok := lastSent[name]; ok && t.Sub(last) < reportEvery {
		lastMu.Unlock()
		return
	}
	lastSent[name] = t
	lastMu.Unlock()
	defer func() { _ = recover() }()
	(*f)(Report{Name: name, Value: v, Stack: stack})
}

// Panicked logs and reports a panic that the caller recovered itself (an HTTP
// handler's middleware), the same as Do does.
func Panicked(name string, v any) { handle(name, v) }

// Do runs fn in the calling goroutine and recovers a panic: it reports whether
// fn panicked. onPanic (optional) runs after the report, itself guarded.
func Do(name string, fn func(), onPanic ...func(v any)) (panicked bool) {
	defer func() {
		if v := recover(); v != nil {
			panicked = true
			handle(name, v)
			for _, f := range onPanic {
				func() {
					defer func() { _ = recover() }()
					f(v)
				}()
			}
		}
	}()
	fn()
	return false
}

// Go runs fn in a new goroutine, guarded as Do.
func Go(name string, fn func(), onPanic ...func(v any)) {
	go Do(name, fn, onPanic...)
}

// Backoff of Loop: the delay before a panicked loop starts again, doubling.
const (
	LoopBackoffMin = 5 * time.Second
	LoopBackoffMax = time.Minute
)

// Loop runs fn until it returns normally or ctx is done (fn always runs once). A panic is recovered
// and fn starts again after a delay that doubles from min to max (and starts
// over once fn has run for longer than max without a panic).
func Loop(ctx context.Context, name string, fn func(ctx context.Context)) {
	LoopWith(ctx, name, LoopBackoffMin, LoopBackoffMax, fn)
}

// LoopWith is Loop with its own delays (tests).
func LoopWith(ctx context.Context, name string, minWait, maxWait time.Duration, fn func(ctx context.Context)) {
	wait := minWait
	for {
		// fn runs at least once, even when ctx is already done: a loop is written to notice that
		// itself and to clean up on the way out.
		start := now()
		if !Do(name, func() { fn(ctx) }) || ctx.Err() != nil {
			return
		}
		if now().Sub(start) > maxWait {
			wait = minWait
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		wait = min(wait*2, maxWait)
	}
}
