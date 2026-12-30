package aggregate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// testClock is a clock the tests move by hand.
type testClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []clockWaiter
}

// clockWaiter is one registered wait.
type clockWaiter struct {
	at time.Time
	ch chan time.Time
}

// newTestClock returns a clock stopped at the given time.
func newTestClock(at time.Time) *testClock {
	return &testClock{now: at}
}

// Now returns the current time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After registers a waiter that fires when the clock passes c.now + d.
func (c *testClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, clockWaiter{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the clock and fires the waiters whose time has come.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	remaining := c.waiters[:0]
	for _, waiter := range c.waiters {
		if waiter.at.After(c.now) {
			remaining = append(remaining, waiter)
			continue
		}
		waiter.ch <- c.now
	}
	c.waiters = remaining
}

// pending returns the number of registered waiters.
func (c *testClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// discardLogger returns a logger that writes nothing.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testBase is the base time of the aggregator tests; it is a 10-minute
// boundary.
var testBase = time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)

// testRetention is the minute retention of the test aggregators.
const testRetention = 7 * 24 * time.Hour

// newTestAggregator returns an aggregator with a nil store; only Add and
// prune may be used.
func newTestAggregator(clock *testClock) *Aggregator {
	return New(nil, "accesslog", discardLogger(), clock, testRetention)
}

// add counts one measurement and fails the test when Add fails.
func add(t *testing.T, aggregator *Aggregator, measurement Measurement) {
	t.Helper()
	if err := aggregator.Add(t.Context(), measurement); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
}

func TestTestClock(t *testing.T) {
	clock := newTestClock(testBase)
	if clock.pending() != 0 {
		t.Fatalf("pending = %d, want 0", clock.pending())
	}
	ready := clock.After(time.Minute)
	if clock.pending() != 1 {
		t.Fatalf("pending = %d, want 1", clock.pending())
	}
	clock.Advance(30 * time.Second)
	select {
	case <-ready:
		t.Fatal("the waiter fired before its time")
	default:
	}
	clock.Advance(30 * time.Second)
	if clock.pending() != 0 {
		t.Fatalf("pending = %d, want 0 after the advance", clock.pending())
	}
	select {
	case at := <-ready:
		if want := testBase.Add(time.Minute); !at.Equal(want) {
			t.Errorf("waiter fired at %v, want %v", at, want)
		}
	default:
		t.Fatal("the waiter did not fire")
	}
	if got := clock.Now(); !got.Equal(testBase.Add(time.Minute)) {
		t.Errorf("Now() = %v, want %v", got, testBase.Add(time.Minute))
	}
}

func TestAddAtStoresPositionWithMeasurement(t *testing.T) {
	clock := newTestClock(testBase.Add(5 * time.Second))
	aggregator := newTestAggregator(clock)
	position := []byte(`{"offset":42}`)
	if err := aggregator.AddAt(t.Context(), Measurement{
		RouteID: 7, Time: testBase.Add(5 * time.Second), Method: "GET", Path: "/api",
		Status: 200, LatencyMS: 5, CountLatency: true,
	}, position); err != nil {
		t.Fatalf("AddAt() error = %v", err)
	}
	if string(aggregator.position) != string(position) || !aggregator.positionNew {
		t.Errorf("position = %s, positionNew = %v; want %s pending a flush", aggregator.position, aggregator.positionNew, position)
	}
	if aggregator.dirty == 0 {
		t.Error("the measurement was not recorded with its position")
	}
	// A line older than retention still advances the reader position, so it is
	// not read again after a restart.
	old := testBase.Add(-8 * 24 * time.Hour)
	next := []byte(`{"offset":43}`)
	if err := aggregator.AddAt(t.Context(), Measurement{
		RouteID: 7, Time: old, Method: "GET", Path: "/api", Status: 200,
	}, next); err != nil {
		t.Fatalf("AddAt() expired error = %v", err)
	}
	if string(aggregator.position) != string(next) || aggregator.expired != 1 {
		t.Errorf("position = %s, expired = %d; want the skipped line's position recorded", aggregator.position, aggregator.expired)
	}
}

func TestAddCountsMinuteAndWindow(t *testing.T) {
	clock := newTestClock(testBase.Add(5 * time.Second))
	aggregator := newTestAggregator(clock)
	add(t, aggregator, Measurement{
		RouteID:      7,
		Time:         testBase.Add(5 * time.Second),
		Method:       "GET",
		Path:         "/api/orders/123",
		Status:       200,
		Bytes:        1024,
		LatencyMS:    12,
		CountLatency: true,
	})
	minute := aggregator.minutes[routeMinuteKey{routeID: 7, minute: testBase}]
	if minute == nil {
		t.Fatal("no minute bucket")
	}
	if minute.requests != 1 || minute.s2xx != 1 || minute.bytes != 1024 {
		t.Errorf("minute bucket = %+v, want one 200 with 1024 bytes", minute)
	}
	if minute.latency.Count() != 1 {
		t.Errorf("minute histogram count = %d, want 1", minute.latency.Count())
	}
	if !minute.dirty {
		t.Error("minute bucket is not dirty")
	}
	window := aggregator.windows[pathWindowKey{
		routeID: 7, window: testBase, method: "GET", pattern: "/api/orders/:n",
	}]
	if window == nil {
		t.Fatal("no window bucket for the normalized pattern")
	}
	if window.requests != 1 || window.latency.Count() != 1 {
		t.Errorf("window bucket = %+v, want one request with latency", window)
	}
}

func TestAddCountsStatusClasses(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		noBackend      bool
		wantS1xx       int64
		wantS2xx       int64
		wantS3xx       int64
		wantS4xx       int64
		wantS5xx       int64
		wantNoBackend  int64
		wantWindowS4xx int64
		wantWindowS5xx int64
	}{
		{name: "informational", status: 101, wantS1xx: 1},
		{name: "success", status: 200, wantS2xx: 1},
		{name: "redirect", status: 301, wantS3xx: 1},
		{name: "client error", status: 404, wantS4xx: 1, wantWindowS4xx: 1},
		{name: "server error", status: 500, wantS5xx: 1, wantWindowS5xx: 1},
		{name: "no backend", status: 503, noBackend: true, wantS5xx: 1, wantNoBackend: 1, wantWindowS5xx: 1},
		{name: "unknown status", status: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := newTestClock(testBase)
			aggregator := newTestAggregator(clock)
			add(t, aggregator, Measurement{
				RouteID:   1,
				Time:      testBase,
				Method:    "GET",
				Path:      "/api/orders/1",
				Status:    tt.status,
				NoBackend: tt.noBackend,
			})
			minute := aggregator.minutes[routeMinuteKey{routeID: 1, minute: testBase}]
			if minute.s1xx != tt.wantS1xx || minute.s2xx != tt.wantS2xx || minute.s3xx != tt.wantS3xx ||
				minute.s4xx != tt.wantS4xx || minute.s5xx != tt.wantS5xx || minute.noBackend != tt.wantNoBackend {
				t.Errorf("minute bucket = %+v, want classes %d/%d/%d/%d/%d and %d without backend",
					minute, tt.wantS1xx, tt.wantS2xx, tt.wantS3xx, tt.wantS4xx, tt.wantS5xx, tt.wantNoBackend)
			}
			window := aggregator.windows[pathWindowKey{routeID: 1, window: testBase, method: "GET", pattern: patternOf(tt.status, "/api/orders/1")}]
			if window == nil {
				t.Fatal("no window bucket")
			}
			if window.s4xx != tt.wantWindowS4xx || window.s5xx != tt.wantWindowS5xx {
				t.Errorf("window bucket = %+v, want %d 4xx and %d 5xx", window, tt.wantWindowS4xx, tt.wantWindowS5xx)
			}
		})
	}
}

// patternOf returns the pattern a status and path are counted under.
func patternOf(status int, path string) string {
	if status == 404 {
		return NotFoundPattern
	}
	return NormalizePath(path)
}

func TestAddSkipsExcludedLatency(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	add(t, aggregator, Measurement{
		RouteID:   1,
		Time:      testBase,
		Method:    "GET",
		Path:      "/ws",
		Status:    101,
		LatencyMS: 45000,
	})
	minute := aggregator.minutes[routeMinuteKey{routeID: 1, minute: testBase}]
	if minute.requests != 1 {
		t.Errorf("requests = %d, want 1", minute.requests)
	}
	if minute.latency.Count() != 0 {
		t.Errorf("histogram count = %d, want 0 for an excluded request", minute.latency.Count())
	}
}

func TestAddCapsPatternsPerWindow(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	for i := 0; i < MaxPatterns; i++ {
		add(t, aggregator, Measurement{
			RouteID: 1,
			Time:    testBase,
			Method:  "GET",
			Path:    fmt.Sprintf("/pattern-%d", i),
			Status:  200,
		})
	}
	windowKey := func(pattern string) pathWindowKey {
		return pathWindowKey{routeID: 1, window: testBase, method: "GET", pattern: pattern}
	}
	if got := len(aggregator.patterns[routeWindowKey{routeID: 1, window: testBase}]); got != MaxPatterns {
		t.Fatalf("known patterns = %d, want %d", got, MaxPatterns)
	}
	add(t, aggregator, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/one-too-many", Status: 200})
	if aggregator.windows[windowKey("/one-too-many")] != nil {
		t.Error("the pattern beyond the cap was recorded")
	}
	other := aggregator.windows[windowKey(OtherPattern)]
	if other == nil || other.requests != 1 {
		t.Errorf("other bucket = %+v, want one request", other)
	}
	// A pattern that was seen before the cap is counted as itself.
	add(t, aggregator, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/pattern-0", Status: 200})
	if bucket := aggregator.windows[windowKey("/pattern-0")]; bucket == nil || bucket.requests != 2 {
		t.Errorf("known pattern bucket = %+v, want two requests", bucket)
	}
}

func TestAddCountsNotFoundUnderOnePattern(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	for _, path := range []string{"/random/xyz", "/.env", "/wp-login.php"} {
		add(t, aggregator, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: path, Status: 404})
	}
	window := aggregator.windows[pathWindowKey{routeID: 1, window: testBase, method: "GET", pattern: NotFoundPattern}]
	if window == nil || window.requests != 3 {
		t.Errorf("not found bucket = %+v, want three requests", window)
	}
	if len(aggregator.patterns[routeWindowKey{routeID: 1, window: testBase}]) != 0 {
		t.Errorf("patterns = %v, want (not found) to stay outside the cap", aggregator.patterns)
	}
}

func TestAddKeepsEveryLineInItsOwnMinute(t *testing.T) {
	clock := newTestClock(testBase.Add(3 * time.Hour))
	aggregator := newTestAggregator(clock)
	at := func(offset time.Duration) Measurement {
		return Measurement{RouteID: 1, Time: testBase.Add(offset), Method: "GET", Path: "/api", Status: 200}
	}
	add(t, aggregator, at(3*time.Hour-time.Minute)) // one minute late
	add(t, aggregator, at(5*time.Minute))           // a backlog line, hours late
	add(t, aggregator, at(5*time.Minute+10*time.Second))
	add(t, aggregator, at(3*time.Minute))
	add(t, aggregator, at(4*time.Hour)) // in the future
	want := map[time.Duration]int64{
		3*time.Hour - time.Minute: 1,
		5 * time.Minute:           2,
		3 * time.Minute:           1,
		3 * time.Hour:             1, // the future line, in the current minute
	}
	if got := len(aggregator.minutes); got != len(want) {
		t.Fatalf("buckets = %d, want %d", got, len(want))
	}
	for offset, requests := range want {
		key := routeMinuteKey{routeID: 1, minute: testBase.Add(offset)}
		if bucket := aggregator.minutes[key]; bucket == nil || bucket.requests != requests {
			t.Errorf("bucket for offset %v = %+v, want %d requests", offset, bucket, requests)
		}
	}
	if aggregator.dirty != 7 {
		t.Errorf("dirty buckets = %d, want 4 minutes and 3 windows", aggregator.dirty)
	}
}

func TestAddSkipsLinesOlderThanTheRetention(t *testing.T) {
	clock := newTestClock(testBase.Add(testRetention + time.Hour))
	aggregator := newTestAggregator(clock)
	add(t, aggregator, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/api", Status: 200})
	if len(aggregator.minutes) != 0 || len(aggregator.windows) != 0 {
		t.Errorf("buckets = %d minutes, %d windows, want none", len(aggregator.minutes), len(aggregator.windows))
	}
	if aggregator.expired != 1 {
		t.Errorf("expired = %d, want 1", aggregator.expired)
	}
}

func TestAddWaitsWhileTheBucketsAreFull(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	aggregator.dirty = maxDirty
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- aggregator.Add(ctx, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/api", Status: 200})
	}()
	select {
	case <-aggregator.full:
	case <-time.After(time.Second):
		t.Fatal("Add did not ask for a flush")
	}
	select {
	case err := <-done:
		t.Fatalf("Add() returned %v while the buckets are full", err)
	case <-time.After(20 * time.Millisecond):
	}
	// A successful flush makes room.
	aggregator.mu.Lock()
	aggregator.dirty = 0
	close(aggregator.written)
	aggregator.written = make(chan struct{})
	aggregator.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("Add() error = %v after the flush", err)
	}
	if len(aggregator.minutes) != 1 {
		t.Errorf("buckets = %d, want the line counted", len(aggregator.minutes))
	}

	aggregator.dirty = maxDirty
	cancel()
	if err := aggregator.Add(ctx, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/api", Status: 200}); !errors.Is(err, context.Canceled) {
		t.Errorf("Add() error = %v, want context.Canceled", err)
	}
}

func TestFlushWithoutContentDoesNothing(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	if err := aggregator.Flush(t.Context()); err != nil {
		t.Fatalf("Flush() error = %v, want nil", err)
	}
}

func TestPruneRemovesClosedBuckets(t *testing.T) {
	clock := newTestClock(testBase)
	aggregator := newTestAggregator(clock)
	add(t, aggregator, Measurement{RouteID: 1, Time: testBase, Method: "GET", Path: "/api", Status: 200})
	// A written minute bucket is removed once its late window passed; the
	// window bucket lives until its own late window ends.
	aggregator.minutes[routeMinuteKey{routeID: 1, minute: testBase}].dirty = false
	aggregator.windows[pathWindowKey{routeID: 1, window: testBase, method: "GET", pattern: "/api"}].dirty = false
	aggregator.prune(testBase.Add(7 * time.Minute))
	if len(aggregator.minutes) != 0 {
		t.Errorf("buckets = %d, want the written bucket removed", len(aggregator.minutes))
	}
	if len(aggregator.windows) != 1 {
		t.Errorf("windows = %d, want the window kept until its late window ends", len(aggregator.windows))
	}
	aggregator.prune(testBase.Add(16 * time.Minute))
	if len(aggregator.windows) != 0 {
		t.Errorf("windows = %d, want the closed window removed", len(aggregator.windows))
	}
	if len(aggregator.patterns) != 0 {
		t.Errorf("patterns = %d, want the closed window removed", len(aggregator.patterns))
	}

	// A bucket with unwritten content stays.
	clock = newTestClock(testBase.Add(11 * time.Minute))
	aggregator = newTestAggregator(clock)
	add(t, aggregator, Measurement{RouteID: 1, Time: testBase.Add(10 * time.Minute), Method: "GET", Path: "/api", Status: 200})
	aggregator.prune(testBase.Add(17 * time.Minute))
	if len(aggregator.minutes) != 1 {
		t.Errorf("buckets = %d, want the unwritten bucket kept", len(aggregator.minutes))
	}
}

func TestNextFlushDelay(t *testing.T) {
	tests := []struct {
		name string
		now  time.Time
		want time.Duration
	}{
		{name: "at the boundary", now: testBase, want: time.Minute + flushDelay},
		{name: "before the flush", now: testBase.Add(30 * time.Second), want: 45 * time.Second},
		{name: "after the flush", now: testBase.Add(20 * time.Second), want: 55 * time.Second},
		{name: "at the flush", now: testBase.Add(flushDelay), want: time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aggregator := New(nil, "accesslog", discardLogger(), newTestClock(tt.now), testRetention)
			if got := aggregator.nextFlushDelay(); got != tt.want {
				t.Errorf("nextFlushDelay() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWrittenUntilLeavesOutTheMinuteInProgress(t *testing.T) {
	for offset, want := range map[time.Duration]time.Duration{
		10 * time.Second: -time.Minute, // the last full minute is not flushed yet
		17 * time.Second: -time.Minute, // it is being written
		20 * time.Second: 0,
		59 * time.Second: 0,
	} {
		if got := WrittenUntil(testBase.Add(offset)); !got.Equal(testBase.Add(want)) {
			t.Errorf("WrittenUntil(%v past the minute) = %v, want %v", offset, got, testBase.Add(want))
		}
	}
}
