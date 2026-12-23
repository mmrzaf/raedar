//go:build integration

package aggregate

import (
	"context"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mmrzaf/raedar/internal/store"
	"github.com/mmrzaf/raedar/internal/testdb"
)

// testSchema creates a schema and returns a migrated store on it, the
// database URL and the schema name.
func testSchema(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	databaseURL, schema := testdb.NewSchema(t, "aggregate")
	st, err := store.Open(ctx, testdb.WithSearchPath(t, databaseURL, schema), discardLogger())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return st, databaseURL, schema
}

// testConn returns a connection to the test schema for direct queries.
func testConn(t *testing.T, databaseURL, schema string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), testdb.WithSearchPath(t, databaseURL, schema))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

// insertRoute adds an app and a route and returns the route ID.
func insertRoute(t *testing.T, st *store.Store, name string) int64 {
	t.Helper()
	ctx := context.Background()
	at := time.Now().UTC()
	appID, err := st.UpsertApp(ctx, "shop", at)
	if err != nil {
		t.Fatalf("UpsertApp() error = %v", err)
	}
	routeID, err := st.UpsertRoute(ctx, store.Route{
		Name:   name,
		AppID:  &appID,
		Kind:   "http",
		Origin: "labels",
	}, at)
	if err != nil {
		t.Fatalf("UpsertRoute() error = %v", err)
	}
	return routeID
}

// waitFor polls until check succeeds or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(timeout)
	for {
		if check() {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal("timed out waiting for the condition")
		}
	}
}

func TestFlushWritesMinutesWindowsAndPosition(t *testing.T) {
	st, databaseURL, schema := testSchema(t)
	ctx := context.Background()
	conn := testConn(t, databaseURL, schema)
	routeID := insertRoute(t, st, "shop@docker")
	clock := newTestClock(testBase.Add(30 * time.Second))
	aggregator := New(st, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	mustAdd(t, aggregator, Measurement{
		RouteID: routeID, Time: testBase.Add(5 * time.Second), Method: "GET", Path: "/api/orders/1",
		Status: 200, Bytes: 100, LatencyMS: 12, CountLatency: true,
	})
	mustAdd(t, aggregator, Measurement{
		RouteID: routeID, Time: testBase.Add(40 * time.Second), Method: "POST", Path: "/api/orders/2",
		Status: 404, Bytes: 50, LatencyMS: 1500, CountLatency: true,
	})
	mustAdd(t, aggregator, Measurement{
		RouteID: routeID, Time: testBase.Add(50 * time.Second), Method: "GET", Path: "/api/orders/1",
		Status: 503, NoBackend: true, Bytes: 10, LatencyMS: 250, CountLatency: true,
	})
	aggregator.SetPosition([]byte(`{"inode":7,"offset":1234}`))
	if err := aggregator.Flush(ctx); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	var requests, s2xx, s4xx, s5xx, noBackend, bytes int64
	var latency []int32
	err := conn.QueryRow(ctx, `select requests, s2xx, s4xx, s5xx, no_backend, bytes, latency
		from route_minute where route_id = $1 and ts = $2`, routeID, testBase).
		Scan(&requests, &s2xx, &s4xx, &s5xx, &noBackend, &bytes, &latency)
	if err != nil {
		t.Fatalf("read route_minute: %v", err)
	}
	if requests != 3 || s2xx != 1 || s4xx != 1 || s5xx != 1 || noBackend != 1 || bytes != 160 {
		t.Errorf("route_minute = %d requests, %d/%d/%d classes, %d without backend, %d bytes; want 3, 1/1/1, 1, 160",
			requests, s2xx, s4xx, s5xx, noBackend, bytes)
	}
	wantLatency := make([]int32, store.Buckets)
	wantLatency[2], wantLatency[8], wantLatency[13] = 1, 1, 1
	if !reflect.DeepEqual(latency, wantLatency) {
		t.Errorf("latency = %v, want %v", latency, wantLatency)
	}
	rows, err := conn.Query(ctx, `select method, pattern, requests, s4xx, s5xx, latency
		from path_window where route_id = $1 and ts = $2 order by method, pattern`, routeID, testBase)
	if err != nil {
		t.Fatalf("read path_window: %v", err)
	}
	defer rows.Close()
	type window struct {
		method, pattern      string
		requests, s4xx, s5xx int64
		latency              []int32
	}
	var windows []window
	for rows.Next() {
		var w window
		if err := rows.Scan(&w.method, &w.pattern, &w.requests, &w.s4xx, &w.s5xx, &w.latency); err != nil {
			t.Fatalf("scan path_window: %v", err)
		}
		windows = append(windows, w)
	}
	if len(windows) != 2 {
		t.Fatalf("path_window rows = %d, want 2", len(windows))
	}
	if windows[0].method != "GET" || windows[0].pattern != "/api/orders/:n" || windows[0].requests != 2 || windows[0].s5xx != 1 {
		t.Errorf("GET window = %+v, want the normalized pattern with two requests", windows[0])
	}
	if windows[1].method != "POST" || windows[1].pattern != NotFoundPattern || windows[1].requests != 1 || windows[1].s4xx != 1 {
		t.Errorf("POST window = %+v, want (not found) with one 4xx", windows[1])
	}
	var position []byte
	var status string
	err = conn.QueryRow(ctx, `select position, status from source_state where source = 'accesslog'`).Scan(&position, &status)
	if err != nil {
		t.Fatalf("read source_state: %v", err)
	}
	if string(position) != `{"inode": 7, "offset": 1234}` {
		t.Errorf("position = %s, want the written position", position)
	}
	if status != "ok" {
		t.Errorf("status = %q, want ok", status)
	}
}

func TestFlushIsAdditiveAcrossRestart(t *testing.T) {
	st, databaseURL, schema := testSchema(t)
	ctx := context.Background()
	conn := testConn(t, databaseURL, schema)
	routeID := insertRoute(t, st, "shop@docker")
	clock := newTestClock(testBase.Add(time.Minute))
	measurement := func(offset time.Duration) Measurement {
		return Measurement{
			RouteID: routeID, Time: testBase.Add(offset), Method: "GET", Path: "/api/orders/1",
			Status: 200, LatencyMS: 12, CountLatency: true,
		}
	}
	first := New(st, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	mustAdd(t, first, measurement(5*time.Second))
	mustAdd(t, first, measurement(20*time.Second))
	first.SetPosition([]byte(`{"inode":7,"offset":100}`))
	if err := first.Flush(ctx); err != nil {
		t.Fatalf("first Flush() error = %v", err)
	}
	// After a restart the source resumes at the stored position; a late line
	// for the same minute must add to the recorded row.
	second := New(st, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	mustAdd(t, second, measurement(50*time.Second))
	if err := second.Flush(ctx); err != nil {
		t.Fatalf("second Flush() error = %v", err)
	}
	// A flush without new content writes nothing.
	if err := second.Flush(ctx); err != nil {
		t.Fatalf("third Flush() error = %v", err)
	}
	var requests int64
	var latency []int32
	err := conn.QueryRow(ctx, `select requests, latency from route_minute where route_id = $1 and ts = $2`,
		routeID, testBase).Scan(&requests, &latency)
	if err != nil {
		t.Fatalf("read route_minute: %v", err)
	}
	if requests != 3 {
		t.Errorf("requests = %d, want 3", requests)
	}
	wantLatency := make([]int32, store.Buckets)
	wantLatency[2] = 3
	if !reflect.DeepEqual(latency, wantLatency) {
		t.Errorf("latency = %v, want %v", latency, wantLatency)
	}
	var windows int64
	if err := conn.QueryRow(ctx, `select sum(requests) from path_window where route_id = $1`, routeID).Scan(&windows); err != nil {
		t.Fatalf("read path_window: %v", err)
	}
	if windows != 3 {
		t.Errorf("window requests = %d, want 3", windows)
	}
}

func TestFlushWritesABacklogToItsOwnMinutesAndQueuesTheirHours(t *testing.T) {
	st, databaseURL, schema := testSchema(t)
	ctx := context.Background()
	conn := testConn(t, databaseURL, schema)
	routeID := insertRoute(t, st, "shop@docker")
	// A backlog read five hours after the fact, for example after a restart.
	clock := newTestClock(testBase.Add(5 * time.Hour))
	aggregator := New(st, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	for _, offset := range []time.Duration{4 * time.Minute, 9 * time.Minute, 4*time.Hour + 59*time.Minute} {
		if err := aggregator.Add(ctx, Measurement{
			RouteID: routeID, Time: testBase.Add(offset), Method: "GET", Path: "/api", Status: 200,
		}); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}
	if err := aggregator.Flush(ctx); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	rows, err := conn.Query(ctx, `select ts, requests from route_minute where route_id = $1 order by ts`, routeID)
	if err != nil {
		t.Fatalf("read route_minute: %v", err)
	}
	var minutes []time.Time
	var requests []int64
	for rows.Next() {
		var ts time.Time
		var count int64
		if err := rows.Scan(&ts, &count); err != nil {
			t.Fatalf("scan route_minute: %v", err)
		}
		minutes = append(minutes, ts.UTC())
		requests = append(requests, count)
	}
	rows.Close()
	wantMinutes := []time.Time{testBase.Add(4 * time.Minute), testBase.Add(9 * time.Minute), testBase.Add(4*time.Hour + 59*time.Minute)}
	if !reflect.DeepEqual(minutes, wantMinutes) {
		t.Errorf("minutes = %v, want %v", minutes, wantMinutes)
	}
	if !reflect.DeepEqual(requests, []int64{1, 1, 1}) {
		t.Errorf("requests = %v, want one per minute", requests)
	}
	// Only the hour the next rollup would not recompute is queued.
	var queued []time.Time
	rows, err = conn.Query(ctx, `select ts from rollup_pending order by ts`)
	if err != nil {
		t.Fatalf("read rollup_pending: %v", err)
	}
	for rows.Next() {
		var ts time.Time
		if err := rows.Scan(&ts); err != nil {
			t.Fatalf("scan rollup_pending: %v", err)
		}
		queued = append(queued, ts.UTC())
	}
	rows.Close()
	if !reflect.DeepEqual(queued, []time.Time{testBase}) {
		t.Errorf("queued = %v, want %v", queued, []time.Time{testBase})
	}

	hours, err := st.Rollup(ctx, testBase.Add(5*time.Hour+5*time.Minute), time.UTC, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("Rollup() error = %v", err)
	}
	if hours != 4 {
		t.Errorf("hours recomputed = %d, want the last three and the queued one", hours)
	}
	var hourly int64
	if err := conn.QueryRow(ctx, `select requests from route_hour where route_id = $1 and ts = $2`, routeID, testBase).Scan(&hourly); err != nil {
		t.Fatalf("read route_hour: %v", err)
	}
	if hourly != 2 {
		t.Errorf("hourly requests = %d, want the two backlog lines", hourly)
	}
	var left int64
	if err := conn.QueryRow(ctx, `select count(*) from rollup_pending`).Scan(&left); err != nil {
		t.Fatalf("count rollup_pending: %v", err)
	}
	if left != 0 {
		t.Errorf("rollup_pending rows = %d, want the queue emptied", left)
	}
}

func TestFlushKeepsBucketsWhileTheDatabaseIsDown(t *testing.T) {
	st, databaseURL, schema := testSchema(t)
	ctx := context.Background()
	conn := testConn(t, databaseURL, schema)
	routeID := insertRoute(t, st, "shop@docker")
	broken, err := store.Open(ctx, testdb.WithSearchPath(t, databaseURL, schema), discardLogger())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	broken.Close()
	clock := newTestClock(testBase.Add(2 * time.Minute))
	aggregator := New(broken, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	for _, offset := range []time.Duration{0, time.Minute} {
		if err := aggregator.Add(ctx, Measurement{
			RouteID: routeID, Time: testBase.Add(offset), Method: "GET", Path: "/api", Status: 200,
		}); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}
	if err := aggregator.Flush(ctx); err == nil {
		t.Fatal("Flush() error = nil, want the closed pool error")
	}
	// However long the database stays unreachable, nothing is dropped.
	clock.Advance(3 * time.Hour)
	aggregator.store = st
	if err := aggregator.Flush(ctx); err != nil {
		t.Fatalf("Flush() after the outage error = %v", err)
	}
	var requests int64
	if err := conn.QueryRow(ctx, `select coalesce(sum(requests), 0) from route_minute`).Scan(&requests); err != nil {
		t.Fatalf("sum route_minute: %v", err)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want both lines written after the outage", requests)
	}
}

func TestRunFlushesAfterTheMinute(t *testing.T) {
	st, databaseURL, schema := testSchema(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := testConn(t, databaseURL, schema)
	routeID := insertRoute(t, st, "shop@docker")
	clock := newTestClock(testBase.Add(10 * time.Second))
	aggregator := New(st, "accesslog", discardLogger(), clock, 7*24*time.Hour)
	mustAdd(t, aggregator, Measurement{
		RouteID: routeID, Time: testBase.Add(10 * time.Second), Method: "GET", Path: "/api", Status: 200,
	})
	done := make(chan error, 1)
	go func() { done <- aggregator.Run(ctx) }()
	waitFor(t, 5*time.Second, func() bool { return clock.pending() > 0 })
	clock.Advance(65 * time.Second) // 10:01:15, the flush of the minute that ended
	waitFor(t, 5*time.Second, func() bool {
		var count int64
		return conn.QueryRow(ctx, `select count(*) from route_minute`).Scan(&count) == nil && count == 1
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not stop")
	}
}

// mustAdd counts one measurement and fails the test when Add fails.
func mustAdd(t *testing.T, aggregator *Aggregator, measurement Measurement) {
	t.Helper()
	if err := aggregator.Add(context.Background(), measurement); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
}

func TestFlushAcceptsAnyRequestLine(t *testing.T) {
	st, _, _ := testSchema(t)
	routeID := insertRoute(t, st, "shop@docker")
	aggregator := New(st, "accesslog", discardLogger(), newTestClock(testBase), 7*24*time.Hour)
	// The text does not compress, because PostgreSQL would shrink it below
	// its limit for index rows.
	long := make([]byte, 6000)
	for i := range long {
		long[i] = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"[rand.IntN(52)]
	}
	for _, path := range []string{"/" + string(long), "/a\x00b", "/a\xffb", "/" + strings.Repeat("é", 3000)} {
		mustAdd(t, aggregator, Measurement{RouteID: routeID, Time: testBase, Method: string(long), Path: path, Status: 200})
	}
	if err := aggregator.Flush(t.Context()); err != nil {
		t.Fatalf("Flush() error = %v, want every request stored", err)
	}
}

func TestLinesPastTheRetentionAreAGap(t *testing.T) {
	st, _, _ := testSchema(t)
	routeID := insertRoute(t, st, "shop@docker")
	aggregator := New(st, "accesslog", discardLogger(), newTestClock(testBase), 24*time.Hour)
	for range 3 {
		mustAdd(t, aggregator, Measurement{RouteID: routeID, Time: testBase.Add(-25 * time.Hour), Method: "GET", Path: "/", Status: 200})
	}
	for range 2 {
		if err := aggregator.Flush(t.Context()); err != nil {
			t.Fatalf("Flush() error = %v", err)
		}
	}
	events, err := st.Events(t.Context(), store.EventGap, testBase.Add(-time.Minute), testBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if len(events) != 1 || events[0].Title != "3 access log lines skipped: older than the minute retention" {
		t.Errorf("events = %+v, want one gap event for the three lines", events)
	}
}
