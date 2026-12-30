package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/store"
)

func TestNextRollupTime(t *testing.T) {
	tehran, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		t.Fatalf("LoadLocation() error = %v", err)
	}
	tests := []struct {
		name     string
		location *time.Location
		now      time.Time
		want     time.Time
	}{
		{
			name: "at the hour boundary",
			now:  time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC),
			want: time.Date(2026, 10, 18, 10, 5, 0, 0, time.UTC),
		},
		{
			name: "before the rollup",
			now:  time.Date(2026, 10, 18, 10, 3, 0, 0, time.UTC),
			want: time.Date(2026, 10, 18, 10, 5, 0, 0, time.UTC),
		},
		{
			name: "at the rollup",
			now:  time.Date(2026, 10, 18, 10, 5, 0, 0, time.UTC),
			want: time.Date(2026, 10, 18, 11, 5, 0, 0, time.UTC),
		},
		{
			name:     "half-hour zone follows local hours",
			location: tehran,
			now:      time.Date(2026, 10, 18, 10, 10, 0, 0, time.UTC),
			want:     time.Date(2026, 10, 18, 10, 35, 0, 0, time.UTC),
		},
		{
			name:     "half-hour zone after the rollup",
			location: tehran,
			now:      time.Date(2026, 10, 18, 10, 40, 0, 0, time.UTC),
			want:     time.Date(2026, 10, 18, 11, 35, 0, 0, time.UTC),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			location := tt.location
			if location == nil {
				location = time.UTC
			}
			got := nextRollupTime(tt.now, location)
			if !got.Equal(tt.want) {
				t.Errorf("nextRollupTime(%v) = %v, want %v", tt.now, got, tt.want)
			}
		})
	}
}

func TestNextDaily(t *testing.T) {
	location := time.FixedZone("UTC+3:30", 3*3600+30*60)
	tests := []struct {
		name string
		now  time.Time
		hour int
		want time.Time
	}{
		{
			name: "before the hour",
			now:  time.Date(2026, 10, 18, 1, 0, 0, 0, location),
			hour: 3,
			want: time.Date(2026, 10, 18, 3, 0, 0, 0, location),
		},
		{
			name: "after the hour",
			now:  time.Date(2026, 10, 18, 4, 0, 0, 0, location),
			hour: 3,
			want: time.Date(2026, 10, 19, 3, 0, 0, 0, location),
		},
		{
			name: "exactly at the hour",
			now:  time.Date(2026, 10, 18, 3, 0, 0, 0, location),
			hour: 3,
			want: time.Date(2026, 10, 19, 3, 0, 0, 0, location),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextTimeOfDay(tt.now, location, tt.hour, 0); !got.Equal(tt.want) {
				t.Errorf("nextTimeOfDay(%v) = %v, want %v", tt.now, got, tt.want)
			}
		})
	}
	// A UTC time crossing the local midnight lands on the right local day.
	now := time.Date(2026, 10, 18, 22, 0, 0, 0, time.UTC) // 01:30 local on the 19th
	want := time.Date(2026, 10, 19, 3, 0, 0, 0, location)
	if got := nextTimeOfDay(now, location, 3, 0); !got.Equal(want) {
		t.Errorf("nextTimeOfDay(%v) = %v, want %v", now, got, want)
	}
}

func TestFirstDigestCatchesUpTheSameDay(t *testing.T) {
	location := time.FixedZone("test", 3*3600+1800)
	at := func(day, hour int) time.Time { return time.Date(2026, 10, day, hour, 0, 0, 0, location) }
	due := func(day, hour int) time.Time { return at(day, hour).Add(digestFlushDelay) }
	nine := config.TimeOfDay{Hour: 9}
	for name, tt := range map[string]struct {
		now  time.Time
		last *time.Time
		want time.Time
	}{
		"missed today":      {at(18, 11), new(at(17, 9)), at(18, 11)},
		"sent today":        {at(18, 11), new(at(18, 9)), due(19, 9)},
		"not due yet":       {at(18, 7), new(at(17, 9)), due(18, 9)},
		"waiting for flush": {at(18, 9).Add(5 * time.Second), new(at(17, 9)), due(18, 9)},
		"yesterday missed":  {at(18, 7), new(at(16, 9)), due(18, 9)},
		"new install":       {at(18, 11), nil, due(19, 9)},
	} {
		if got := firstDigest(tt.now, location, nine, tt.last); !got.Equal(tt.want) {
			t.Errorf("%s: firstDigest() = %v, want %v", name, got, tt.want)
		}
	}
}

// fakeSamples returns a fixed host sample or error.
type fakeSamples struct {
	sample *store.HostMinute
	err    error
}

func (f fakeSamples) LatestHostSample(context.Context) (*store.HostMinute, error) {
	return f.sample, f.err
}

func TestHTTPServerHasReadAndIdleTimeouts(t *testing.T) {
	server := newHTTPServer(":8080", http.NewServeMux(), context.Background())
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 || server.IdleTimeout <= 0 {
		t.Errorf("server timeouts = header %v, read %v, idle %v; want all set",
			server.ReadHeaderTimeout, server.ReadTimeout, server.IdleTimeout)
	}
	if server.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want unset so log streams stay open", server.WriteTimeout)
	}
}

func TestDatabaseWritable(t *testing.T) {
	now := time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		samples fakeSamples
		want    bool
	}{
		{name: "fresh sample", samples: fakeSamples{sample: &store.HostMinute{TS: now.Add(-time.Minute)}}, want: true},
		{name: "sample at the limit", samples: fakeSamples{sample: &store.HostMinute{TS: now.Add(-maxSampleAge)}}, want: true},
		{name: "stale sample", samples: fakeSamples{sample: &store.HostMinute{TS: now.Add(-maxSampleAge - time.Second)}}},
		{name: "no sample yet", samples: fakeSamples{}},
		{name: "database error", samples: fakeSamples{err: errors.New("connection refused")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := databaseWritable(context.Background(), tt.samples, now); got != tt.want {
				t.Errorf("databaseWritable() = %v, want %v", got, tt.want)
			}
		})
	}
}

// lockFunc is a lock keeper made of a function.
type lockFunc func() error

func (f lockFunc) KeepLock(context.Context) error { return f() }

func TestCheckLockStopsOnlyForAnotherInstance(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	outage := lockFunc(func() error { return errors.New("connection refused") })
	if err := checkLock(t.Context(), outage, logger); err != nil {
		t.Errorf("checkLock() during an outage = %v, want Raedar to keep running", err)
	}
	taken := lockFunc(func() error { return fmt.Errorf("take: %w", store.ErrLockTaken) })
	if err := checkLock(t.Context(), taken, logger); !errors.Is(err, store.ErrLockTaken) {
		t.Errorf("checkLock() = %v, want ErrLockTaken", err)
	}
}
