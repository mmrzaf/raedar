package aggregate

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/mmrzaf/raedar/internal/backoff"
	"github.com/mmrzaf/raedar/internal/clock"
	"github.com/mmrzaf/raedar/internal/store"
)

const (
	// flushDelay is how long after a minute boundary the buckets are written.
	flushDelay = 15 * time.Second
	// flushTime is how long writing the buckets may take.
	flushTime = 5 * time.Second
	// lateWindow is how long a bucket stays in memory after it ends, measured
	// against the newest line read, so lines that arrive slightly out of
	// order join the bucket before it is written for good.
	lateWindow = 5 * time.Minute
	// maxDirty bounds the buckets with unwritten content. When the source
	// reads faster than once-a-minute flushes write, as when it catches up
	// after downtime, reaching the bound flushes early; while the database
	// cannot be written, Add waits instead of growing or dropping data.
	maxDirty = 20000
	// retryBase and retryMax bound the delay before a failed flush is retried.
	retryBase = time.Second
	retryMax  = 30 * time.Second
	// MaxPatterns is the number of distinct path patterns kept per route and
	// 10-minute window; further patterns are counted under OtherPattern.
	MaxPatterns = 300
	// maxMethod and maxPattern bound the bytes of a method and a pattern. They
	// are part of path_window's primary key, and PostgreSQL refuses index rows
	// over about 2,700 bytes, which would fail every later flush too.
	maxMethod  = 32
	maxPattern = 2048
)

// Measurement is one access log line reduced to what the aggregator counts.
type Measurement struct {
	// RouteID is the route's row ID.
	RouteID int64
	// Time is when the request completed.
	Time time.Time
	// Method is the request method.
	Method string
	// Path is the request path.
	Path string
	// Status is the downstream response status.
	Status int
	// NoBackend reports whether Traefik answered because it could not reach a
	// backend.
	NoBackend bool
	// Bytes is the response size.
	Bytes int64
	// LatencyMS is the request duration in milliseconds.
	LatencyMS float64
	// CountLatency reports whether the duration is added to the histogram;
	// protocol upgrades and ignored paths are not.
	CountLatency bool
}

// Aggregator keeps open per-minute route buckets and per-path window buckets
// and writes them to the database. It is safe for concurrent use.
type Aggregator struct {
	store     *store.Store
	source    string
	logger    *slog.Logger
	clock     clock.Clock
	retention time.Duration

	mu          sync.Mutex
	minutes     map[routeMinuteKey]*minuteBucket
	windows     map[pathWindowKey]*windowBucket
	patterns    map[routeWindowKey]map[string]bool
	position    []byte
	positionNew bool
	// newest is the time of the newest line counted; buckets close relative
	// to it, so a backlog read long after the fact still fills its own
	// minutes.
	newest time.Time
	// dirty counts the buckets with unwritten content.
	dirty int
	// expired counts the lines skipped since the last flush because they are
	// older than the minute retention.
	expired int64
	// events are recorded in the same transaction as the next flush, such as
	// gaps for lines that were skipped.
	events []store.Event
	// written is closed and replaced after every successful flush; Add waits
	// on it while the unwritten buckets are at their bound.
	written chan struct{}
	// flushes counts the successful flushes.
	flushes uint64
	// full asks Run to flush before the next minute.
	full chan struct{}
}

// routeMinuteKey identifies one route's minute bucket.
type routeMinuteKey struct {
	routeID int64
	minute  time.Time
}

// routeWindowKey identifies one route's 10-minute window.
type routeWindowKey struct {
	routeID int64
	window  time.Time
}

// pathWindowKey identifies one pattern's window bucket.
type pathWindowKey struct {
	routeID int64
	window  time.Time
	method  string
	pattern string
}

// minuteBucket is the content of one route minute that has not been written
// yet.
type minuteBucket struct {
	requests, s1xx, s2xx, s3xx, s4xx, s5xx int64
	noBackend, bytes                       int64
	latency                                store.Histogram
	dirty                                  bool
}

// windowBucket is the content of one pattern window that has not been written
// yet.
type windowBucket struct {
	requests, s4xx, s5xx int64
	latency              store.Histogram
	dirty                bool
}

// New returns an aggregator that writes through st for the given source.
// Lines older than retention, the minute retention, are skipped: their rows
// would be deleted at the next cleanup and their hours can no longer be
// rolled up.
func New(st *store.Store, source string, logger *slog.Logger, clock clock.Clock, retention time.Duration) *Aggregator {
	return &Aggregator{
		store:     st,
		source:    source,
		logger:    logger,
		clock:     clock,
		retention: retention,
		minutes:   make(map[routeMinuteKey]*minuteBucket),
		windows:   make(map[pathWindowKey]*windowBucket),
		patterns:  make(map[routeWindowKey]map[string]bool),
		written:   make(chan struct{}),
		full:      make(chan struct{}, 1),
	}
}

// Add counts one measurement without changing the source position.
func (a *Aggregator) Add(ctx context.Context, measurement Measurement) error {
	return a.AddAt(ctx, measurement, nil)
}

// AddAt counts one measurement in its own minute, however late it arrives; a
// time in the future counts in the current minute. When position is not nil,
// it is recorded in the same critical section as the measurement, so a flush
// writes both or neither. While the unwritten buckets are at their bound,
// AddAt waits for a flush, so a source that cannot be written stops reading
// instead of losing lines. It returns ctx's error when ctx ends first.
func (a *Aggregator) AddAt(ctx context.Context, measurement Measurement, position []byte) error {
	a.mu.Lock()
	for a.dirty >= maxDirty {
		written := a.written
		a.requestFlush()
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-written:
		}
		a.mu.Lock()
	}
	defer a.mu.Unlock()
	now := a.clock.Now()
	minute := measurement.Time.UTC().Truncate(time.Minute)
	if current := now.Truncate(time.Minute); minute.After(current) {
		minute = current
	}
	if a.retention > 0 && minute.Before(now.Add(-a.retention)) {
		a.expired++
		if position != nil {
			a.position = position
			a.positionNew = true
		}
		return nil
	}
	if minute.After(a.newest) {
		a.newest = minute
	}
	measurement.Method = storable(measurement.Method, maxMethod)
	key := routeMinuteKey{routeID: measurement.RouteID, minute: minute}
	bucket := a.minutes[key]
	if bucket == nil {
		bucket = &minuteBucket{}
		a.minutes[key] = bucket
	}
	if !bucket.dirty {
		a.dirty++
	}
	bucket.add(measurement)
	windowKey := routeWindowKey{routeID: measurement.RouteID, window: minute.Truncate(store.PathWindowLength)}
	pathKey := pathWindowKey{
		routeID: measurement.RouteID,
		window:  windowKey.window,
		method:  measurement.Method,
		pattern: a.pattern(windowKey, measurement),
	}
	window := a.windows[pathKey]
	if window == nil {
		window = &windowBucket{}
		a.windows[pathKey] = window
	}
	if !window.dirty {
		a.dirty++
	}
	window.add(measurement)
	if position != nil {
		a.position = position
		a.positionNew = true
	}
	if a.dirty >= maxDirty {
		a.requestFlush()
	}
	return nil
}

// requestFlush asks Run to flush now. The caller holds a.mu.
func (a *Aggregator) requestFlush() {
	select {
	case a.full <- struct{}{}:
	default:
	}
}

// SetPosition records how far the source has read; the position is written
// with the next flush.
func (a *Aggregator) SetPosition(position []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.position = position
	a.positionNew = true
}

// RecordGap records the advanced reader position together with a gap event,
// so the next flush writes both in one transaction.
func (a *Aggregator) RecordGap(_ context.Context, position []byte, event store.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if position != nil {
		a.position = position
		a.positionNew = true
	}
	a.events = append(a.events, event)
	a.requestFlush()
	return nil
}

// Flush writes the accumulated buckets and the source position in one
// transaction and clears what it wrote. Buckets stay in memory for lines that
// arrive slightly out of order. When the write fails, everything stays
// unwritten for the next attempt.
func (a *Aggregator) Flush(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock.Now()
	flush := store.Flush{
		Source: a.source,
		At:     now,
	}
	if a.positionNew {
		flush.Position = a.position
	}
	for key, bucket := range a.minutes {
		if !bucket.dirty {
			continue
		}
		flush.Minutes = append(flush.Minutes, store.RouteMinute{
			RouteID:   key.routeID,
			TS:        key.minute,
			Requests:  bucket.requests,
			S1xx:      bucket.s1xx,
			S2xx:      bucket.s2xx,
			S3xx:      bucket.s3xx,
			S4xx:      bucket.s4xx,
			S5xx:      bucket.s5xx,
			NoBackend: bucket.noBackend,
			Bytes:     bucket.bytes,
			Latency:   bucket.latency.Counts(),
		})
	}
	for key, bucket := range a.windows {
		if !bucket.dirty {
			continue
		}
		flush.Windows = append(flush.Windows, store.PathWindow{
			RouteID:  key.routeID,
			TS:       key.window,
			Method:   key.method,
			Pattern:  key.pattern,
			Requests: bucket.requests,
			S4xx:     bucket.s4xx,
			S5xx:     bucket.s5xx,
			Latency:  bucket.latency.Counts(),
		})
	}
	if a.expired > 0 {
		title := fmt.Sprintf("%d access log lines skipped: older than the minute retention", a.expired)
		a.logger.Warn(title, slog.Duration("retention", a.retention))
		flush.Events = append(flush.Events, store.Event{
			TS:       now,
			Kind:     store.EventGap,
			Severity: store.SeverityWarning,
			Subject:  a.source,
			Title:    title,
			Data:     fmt.Appendf(nil, `{"lines":%d}`, a.expired),
		})
	}
	flush.Events = append(flush.Events, a.events...)
	sortMinuteRows(flush.Minutes)
	sortWindowRows(flush.Windows)
	if len(flush.Minutes) == 0 && len(flush.Windows) == 0 && len(flush.Position) == 0 && len(flush.Events) == 0 {
		return nil
	}
	if err := a.store.FlushBuckets(ctx, flush); err != nil {
		return err
	}
	for _, bucket := range a.minutes {
		if bucket.dirty {
			bucket.clear()
		}
	}
	for _, bucket := range a.windows {
		if bucket.dirty {
			bucket.clear()
		}
	}
	a.positionNew = false
	a.dirty = 0
	a.expired = 0
	a.events = nil
	a.flushes++
	close(a.written)
	a.written = make(chan struct{})
	edge := a.newest
	if edge.After(now) {
		edge = now
	}
	a.prune(edge)
	return nil
}

// Run writes the buckets fifteen seconds after every minute boundary, and
// sooner when the unwritten buckets reach their bound, until ctx is done. A
// failed write is retried with a growing delay.
func (a *Aggregator) Run(ctx context.Context) error {
	retries := backoff.New(retryBase, retryMax)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-a.clock.After(a.nextFlushDelay()):
		case <-a.full:
		}
		if err := a.Flush(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			a.logger.Warn("flush access log buckets", slog.String("error", err.Error()))
			select {
			case <-ctx.Done():
				return nil
			case <-a.clock.After(retries.Next()):
			}
			continue
		}
		retries.Reset()
	}
}

// WrittenUntil returns the end of the last minute whose requests are in the
// database at the given time. No rows after it means not written yet, not that
// there were no requests.
func WrittenUntil(now time.Time) time.Time {
	return now.Add(-flushDelay - flushTime).Truncate(time.Minute)
}

// nextFlushDelay returns how long to wait for the next flush.
func (a *Aggregator) nextFlushDelay() time.Duration {
	now := a.clock.Now()
	return now.Truncate(time.Minute).Add(time.Minute + flushDelay).Sub(now)
}

// add counts one measurement in the minute bucket.
func (b *minuteBucket) add(measurement Measurement) {
	b.requests++
	b.bytes += measurement.Bytes
	switch statusClass(measurement.Status) {
	case 1:
		b.s1xx++
	case 2:
		b.s2xx++
	case 3:
		b.s3xx++
	case 4:
		b.s4xx++
	case 5:
		b.s5xx++
	}
	if measurement.NoBackend {
		b.noBackend++
	}
	if measurement.CountLatency {
		b.latency.Add(measurement.LatencyMS)
	}
	b.dirty = true
}

// clear resets the content a flush wrote.
func (b *minuteBucket) clear() {
	*b = minuteBucket{}
}

// add counts one measurement in the pattern window bucket.
func (b *windowBucket) add(measurement Measurement) {
	b.requests++
	switch statusClass(measurement.Status) {
	case 4:
		b.s4xx++
	case 5:
		b.s5xx++
	}
	if measurement.CountLatency {
		b.latency.Add(measurement.LatencyMS)
	}
	b.dirty = true
}

// clear resets the content a flush wrote.
func (b *windowBucket) clear() {
	*b = windowBucket{}
}

// statusClass returns the status class of a response, 0 when the status is
// unknown.
func statusClass(status int) int {
	if status < 100 || status > 599 {
		return 0
	}
	return status / 100
}

// pattern returns the pattern a measurement counts under, applying the cap on
// distinct patterns per route and window.
func (a *Aggregator) pattern(key routeWindowKey, measurement Measurement) string {
	if measurement.Status == 404 {
		return NotFoundPattern
	}
	pattern := storable(NormalizePath(measurement.Path), maxPattern)
	known := a.patterns[key]
	if known == nil {
		known = make(map[string]bool)
		a.patterns[key] = known
	}
	if known[pattern] {
		return pattern
	}
	if len(known) >= MaxPatterns {
		return OtherPattern
	}
	known[pattern] = true
	return pattern
}

// prune removes the buckets that are fully written and ended more than
// lateWindow before edge, the newest line's minute capped at the clock.
func (a *Aggregator) prune(edge time.Time) {
	for key, bucket := range a.minutes {
		if !bucket.dirty && edge.After(key.minute.Add(time.Minute+lateWindow)) {
			delete(a.minutes, key)
		}
	}
	for key, bucket := range a.windows {
		if !bucket.dirty && edge.After(key.window.Add(store.PathWindowLength+lateWindow)) {
			delete(a.windows, key)
		}
	}
	for key := range a.patterns {
		if edge.After(key.window.Add(store.PathWindowLength + lateWindow)) {
			delete(a.patterns, key)
		}
	}
}

// sortMinuteRows orders the flush rows by route and minute.
func sortMinuteRows(rows []store.RouteMinute) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TS.Equal(rows[j].TS) {
			return rows[i].RouteID < rows[j].RouteID
		}
		return rows[i].TS.Before(rows[j].TS)
	})
}

// sortWindowRows orders the flush rows by window, route, method and pattern.
func sortWindowRows(rows []store.PathWindow) {
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].TS.Equal(rows[j].TS) {
			return rows[i].TS.Before(rows[j].TS)
		}
		if rows[i].RouteID != rows[j].RouteID {
			return rows[i].RouteID < rows[j].RouteID
		}
		if rows[i].Method != rows[j].Method {
			return rows[i].Method < rows[j].Method
		}
		return rows[i].Pattern < rows[j].Pattern
	})
}

// Delta is one minute bucket whose content was not written yet.
type Delta struct {
	// RouteID is the route.
	RouteID int64
	// TS is the start of the minute.
	TS time.Time
	// Requests counts all requests.
	Requests int64
	// S1xx to S5xx count the responses by status class.
	S1xx, S2xx, S3xx, S4xx, S5xx int64
	// NoBackend counts requests Traefik answered without a backend.
	NoBackend int64
	// Bytes is the total response size.
	Bytes int64
	// Latency is the latency histogram.
	Latency store.Histogram
}

// Flushes returns the number of successful flushes. It waits for a flush that
// is being written.
func (a *Aggregator) Flushes() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.flushes
}

// Deltas returns the unwritten minute buckets at or after from, and the number
// of flushes before them. Rows read from the database add up with the buckets
// as long as Flushes still returns that number.
func (a *Aggregator) Deltas(from time.Time) ([]Delta, uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var deltas []Delta
	for key, bucket := range a.minutes {
		if !bucket.dirty || key.minute.Before(from) {
			continue
		}
		deltas = append(deltas, Delta{
			RouteID:   key.routeID,
			TS:        key.minute,
			Requests:  bucket.requests,
			S1xx:      bucket.s1xx,
			S2xx:      bucket.s2xx,
			S3xx:      bucket.s3xx,
			S4xx:      bucket.s4xx,
			S5xx:      bucket.s5xx,
			NoBackend: bucket.noBackend,
			Bytes:     bucket.bytes,
			Latency:   bucket.latency,
		})
	}
	sort.Slice(deltas, func(i, j int) bool {
		if deltas[i].TS.Equal(deltas[j].TS) {
			return deltas[i].RouteID < deltas[j].RouteID
		}
		return deltas[i].TS.Before(deltas[j].TS)
	})
	return deltas, a.flushes
}
