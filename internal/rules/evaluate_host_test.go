package rules

import (
	"math"
	"testing"
	"time"

	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

func TestUnknownContainerStateDoesNotFireOrResolve(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	engine := &Engine{
		cfg:     &config.Config{Rules: config.RulesConfig{ResolveAfter: 5 * time.Minute}},
		pending: make(map[store.IncidentKey]*pending),
		closing: make(map[store.IncidentKey]time.Time),
	}
	slot := &slotInfo{
		slotID: 1, subject: "shop / api #1", alerts: true, stateKnown: false,
	}
	s := &snapshot{
		slots:  map[int64]*slotInfo{1: slot},
		open:   map[store.IncidentKey]store.Incident{},
		now:    now,
		routes: map[int64]*routeInfo{},
	}
	unknown := make(map[string]bool)
	for _, reading := range engine.containerReadings(now, s) {
		if reading.rule == RuleContainerUnhealthy || reading.rule == RuleContainerStopped {
			if !reading.unknown || reading.firing {
				t.Errorf("%s reading = %+v, want unknown and not firing", reading.rule, reading)
			}
			unknown[reading.rule] = true
		}
	}
	if len(unknown) != 2 {
		t.Fatalf("unknown rules = %v, want both unhealthy and stopped", unknown)
	}

	// An open incident stays open when the reading is unknown.
	key := store.IncidentKey{Rule: RuleContainerUnhealthy, Subject: slot.subject}
	s.open[key] = store.Incident{ID: 9, Rule: RuleContainerUnhealthy, Subject: slot.subject, Severity: store.SeverityWarning}
	reading := reading{rule: RuleContainerUnhealthy, subject: slot.subject, unknown: true}
	change, err := engine.apply(t.Context(), reading, now, s)
	if err != nil || change != nil {
		t.Fatalf("apply(unknown) = %+v, %v; want no change", change, err)
	}
	if _, stillOpen := s.open[key]; !stillOpen {
		t.Error("an unknown container state resolved the open incident")
	}

	// Persisted containers have no state until Docker answers; live containers
	// do.
	app := &discovery.App{ID: 1, Name: "shop", Alerts: true, Slots: map[string]*discovery.Slot{}}
	persisted := &discovery.Container{ID: "c1", State: ""}
	live := &discovery.Container{ID: "c2", State: "running", Health: "healthy"}
	app.Slots["api #1"] = &discovery.Slot{ID: 1, Key: "api #1", Container: persisted}
	app.Slots["api #2"] = &discovery.Slot{ID: 2, Key: "api #2", Container: live}
	loaded := &snapshot{
		model:  &discovery.Model{Apps: map[string]*discovery.App{"shop": app}},
		routes: map[int64]*routeInfo{}, slots: map[int64]*slotInfo{},
	}
	loaded.fillModel()
	if loaded.slots[1].stateKnown {
		t.Error("persisted container without a state was treated as known")
	}
	if !loaded.slots[2].stateKnown || !loaded.slots[2].running {
		t.Error("live container state was not used")
	}
}

func TestDiskReadingsIncludeFreeSpaceAndGrowth(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	engine := &Engine{cfg: &config.Config{
		HostName: "host-1",
		Rules: config.RulesConfig{
			DiskWarn: 85, DiskCrit: 95, DiskFullWithin: 72 * time.Hour,
			HostMemoryMinAvailable: 5, ResolveAfter: 5 * time.Minute,
		},
	}}
	s := &snapshot{
		now: now,
		disks: map[string][]store.DiskMinute{
			"/": {
				{Disk: "/", TS: now.Add(-24 * time.Hour), SizeBytes: 100 << 30, UsedBytes: 80 << 30, AvailBytes: 20 << 30, Inodes: 1000, InodesUsed: 800},
				{Disk: "/", TS: now, SizeBytes: 100 << 30, UsedBytes: 90 << 30, AvailBytes: 10 << 30, Inodes: 1000, InodesUsed: 900},
			},
		},
		open: map[store.IncidentKey]store.Incident{},
	}
	readings := engine.hostReadings(now, s)
	var disk, inodes *reading
	for i := range readings {
		switch readings[i].rule {
		case RuleHostDisk:
			disk = &readings[i]
		case RuleHostInodes:
			inodes = &readings[i]
		}
	}
	if disk == nil || inodes == nil {
		t.Fatalf("readings = %+v, want host.disk and host.inodes", readings)
	}
	if got := disk.details["avail_bytes"]; got != int64(10<<30) {
		t.Errorf("host.disk avail_bytes = %v, want %d", got, int64(10<<30))
	}
	if got, ok := disk.details["growth_bytes_per_day"].(float64); !ok || math.Abs(got-float64(10<<30)) > 1 {
		t.Errorf("host.disk growth_bytes_per_day = %v, want about %d", disk.details["growth_bytes_per_day"], int64(10<<30))
	}
	if got := inodes.details["avail_inodes"]; got != int64(100) {
		t.Errorf("host.inodes avail_inodes = %v, want 100", got)
	}
}

func TestForecastClampsTinyGrowth(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	cfg := &config.Config{Rules: config.RulesConfig{DiskFullWithin: 72 * time.Hour}}
	engine := &Engine{cfg: cfg}
	// One byte of growth over a day is far beyond the horizon and used to
	// overflow time.Duration into a negative projection.
	samples := []store.DiskMinute{
		{Disk: "/", TS: now.Add(-24 * time.Hour), SizeBytes: 100 << 30, UsedBytes: 50 << 30, AvailBytes: 50 << 30},
		{Disk: "/", TS: now, SizeBytes: 100 << 30, UsedBytes: 50<<30 + 1, AvailBytes: 50<<30 - 1},
	}
	reading, ok := engine.forecastReading("/", samples, cfg, map[store.IncidentKey]store.Incident{})
	if !ok {
		t.Fatal("forecastReading() returned no reading")
	}
	if reading.firing {
		t.Errorf("forecast fired on one byte of growth: %+v", reading)
	}
	days, ok := reading.details["days_until_full"].(float64)
	if !ok || math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 || days > maxForecastDays {
		t.Errorf("days_until_full = %v, want a clamped positive finite value", reading.details["days_until_full"])
	}

	// Real growth toward a full filesystem still fires.
	samples[1].UsedBytes = 90 << 30
	samples[1].AvailBytes = 10 << 30
	reading, _ = engine.forecastReading("/", samples, cfg, map[store.IncidentKey]store.Incident{})
	if !reading.firing {
		t.Errorf("forecast did not fire for a filesystem filling in about a day: %+v", reading)
	}
}

func TestHostMemoryIgnoresStaleSamples(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	engine := &Engine{cfg: &config.Config{
		HostName: "host-1",
		Rules:    config.RulesConfig{HostMemoryMinAvailable: 5, ResolveAfter: 5 * time.Minute},
	}}
	readingFor := func(host *store.HostMinute) reading {
		t.Helper()
		readings := engine.hostReadings(now, &snapshot{host: host, open: map[store.IncidentKey]store.Incident{}})
		for _, reading := range readings {
			if reading.rule == RuleHostMemory {
				return reading
			}
		}
		t.Fatal("no host.memory reading")
		return reading{}
	}

	if got := readingFor(nil); !got.unknown || got.firing {
		t.Errorf("reading without a sample = %+v, want unknown and not firing", got)
	}
	stale := &store.HostMinute{TS: now.Add(-hostSampleMaxAge - time.Second), MemTotal: 1000, MemAvailable: 40}
	if got := readingFor(stale); !got.unknown || got.firing {
		t.Errorf("stale sample reading = %+v, want unknown and not firing", got)
	}
	fresh := &store.HostMinute{TS: now.Add(-time.Minute), MemTotal: 1000, MemAvailable: 40}
	if got := readingFor(fresh); got.unknown || !got.firing {
		t.Errorf("fresh sample reading = %+v, want a firing reading", got)
	}
}
