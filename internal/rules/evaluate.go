package rules

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"time"

	"github.com/mmrzaf/raedar/internal/aggregate"
	"github.com/mmrzaf/raedar/internal/config"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

// snapshot is the data one evaluation reads.
type snapshot struct {
	now   time.Time
	model *discovery.Model
	open  map[store.IncidentKey]store.Incident

	routes    map[int64]*routeInfo
	slots     map[int64]*slotInfo
	baselines map[int64]store.Baseline
	probes    map[int64]store.ProbeState

	windows    map[time.Duration]map[int64]*store.RouteWindow
	pathErrors map[int64]pathTop
	pathSlow   map[int64]pathTop

	slotSamples map[int64]store.SlotSample
	crashes     map[int64][]store.Event

	host    *store.HostMinute
	disks   map[string][]store.DiskMinute
	units   []store.Unit
	certs   []store.Cert
	peers   []store.Peer
	sources []store.SourceState
}

// routeInfo is what the rules need about one route.
type routeInfo struct {
	route   *discovery.Route
	app     *discovery.App
	routeID int64
}

// slotInfo is what the rules need about one slot.
type slotInfo struct {
	app      *discovery.App
	appID    *int64
	slotID   int64
	key      string
	subject  string
	critical bool
	alerts   bool
	health   string
	state    string
	running  bool
	// stateKnown reports whether the container state came from Docker. A
	// container loaded from the database before the first resync has no state
	// until Docker answers.
	stateKnown bool
	// startedAt is when the container last started, zero when unknown.
	startedAt time.Time
}

// pathTop is the path that leads a rule's context.
type pathTop struct {
	path     string // method and pattern
	requests int64
	s5xx     int64
	p95      float64
}

// collect reads everything one evaluation needs.
func (e *Engine) collect(ctx context.Context, now time.Time) (*snapshot, error) {
	s := &snapshot{
		now:        now,
		model:      e.model.Model(),
		routes:     make(map[int64]*routeInfo),
		slots:      make(map[int64]*slotInfo),
		baselines:  make(map[int64]store.Baseline),
		windows:    make(map[time.Duration]map[int64]*store.RouteWindow),
		pathErrors: make(map[int64]pathTop),
		pathSlow:   make(map[int64]pathTop),
		disks:      make(map[string][]store.DiskMinute),
	}
	open, err := e.store.OpenIncidents(ctx)
	if err != nil {
		return nil, err
	}
	s.open = open
	s.fillModel()
	hour := now.In(e.cfg.Location).Hour()
	baselines, err := e.store.Baselines(ctx)
	if err != nil {
		return nil, err
	}
	for _, baseline := range baselines {
		if baseline.HourOfDay == hour {
			s.baselines[baseline.RouteID] = baseline
		}
	}
	for _, length := range []time.Duration{routeDownWindow, routeErrorsWindow, routeSlowWindow} {
		windows, err := e.window(ctx, now, length)
		if err != nil {
			return nil, err
		}
		s.windows[length] = windows
	}
	end := now.Truncate(time.Minute)
	// Paths are stored in 10-minute windows, so the one the rule's window
	// starts in is part of it.
	errors, err := e.store.PathWindows(ctx, end.Add(-routeErrorsWindow).Truncate(store.PathWindowLength), end)
	if err != nil {
		return nil, err
	}
	s.pathErrors = topByErrors(errors)
	slow, err := e.store.PathWindows(ctx, end.Add(-routeSlowWindow).Truncate(store.PathWindowLength), end)
	if err != nil {
		return nil, err
	}
	s.pathSlow = topByLatency(slow, routeSlowPathMinRequests)
	if s.slotSamples, err = e.store.SlotSamples(ctx, now.Add(-slotSampleWindow)); err != nil {
		return nil, err
	}
	crashes, err := e.store.Events(ctx, store.EventCrashed, now.Add(-max(crashLookback, e.cfg.Rules.CrashLoopWindow)), now.Add(time.Second))
	if err != nil {
		return nil, err
	}
	s.crashes = make(map[int64][]store.Event)
	for _, event := range crashes {
		if event.SlotID != nil {
			s.crashes[*event.SlotID] = append(s.crashes[*event.SlotID], event)
		}
	}
	if s.host, err = e.store.LatestHostSample(ctx); err != nil {
		return nil, err
	}
	if s.disks, err = e.store.DiskSamples(ctx, now.Add(-diskHistory)); err != nil {
		return nil, err
	}
	if s.units, err = e.store.Units(ctx); err != nil {
		return nil, err
	}
	if s.certs, err = e.store.Certs(ctx); err != nil {
		return nil, err
	}
	if s.peers, err = e.store.Peers(ctx); err != nil {
		return nil, err
	}
	if s.sources, err = e.store.SourceStates(ctx); err != nil {
		return nil, err
	}
	if e.cfg.Probe.Enabled {
		if s.probes, err = e.store.ProbeStates(ctx); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// fillModel indexes the model the way the rules read it.
func (s *snapshot) fillModel() {
	for _, route := range s.model.Routes {
		if route.ID == 0 || route.Ignored {
			continue
		}
		s.routes[route.ID] = &routeInfo{route: route, app: route.App, routeID: route.ID}
	}
	for _, app := range s.model.Apps {
		for _, slot := range app.Slots {
			if slot.ID == 0 {
				continue
			}
			info := &slotInfo{
				app:      app,
				slotID:   slot.ID,
				key:      slot.Key,
				subject:  app.Name + " / " + slot.Key,
				critical: app.Critical,
				alerts:   app.Alerts,
			}
			if app.ID > 0 {
				appID := app.ID
				info.appID = &appID
			}
			if slot.Container != nil {
				info.health = slot.Container.Health
				info.state = slot.Container.State
				info.running = slot.Container.State == "running"
				info.startedAt = slot.Container.StartedAt
				info.stateKnown = slot.Container.State != ""
			} else {
				// A slot without a container is known to have none.
				info.stateKnown = true
			}
			s.slots[slot.ID] = info
		}
	}
}

// window returns the route data of one window, including the aggregator's
// unwritten buckets.
func (e *Engine) window(ctx context.Context, now time.Time, length time.Duration) (map[int64]*store.RouteWindow, error) {
	end := now.Truncate(time.Minute)
	start := end.Add(-length)
	rows, deltas, err := e.routeWindows(ctx, start, end)
	if err != nil {
		return nil, err
	}
	merged := make(map[int64]*store.RouteWindow, len(rows))
	for _, row := range rows {
		merged[row.RouteID] = &row
	}
	for _, delta := range deltas {
		if delta.TS.Before(start) || !delta.TS.Before(end) {
			continue
		}
		window := merged[delta.RouteID]
		if window == nil {
			window = &store.RouteWindow{RouteID: delta.RouteID}
			merged[delta.RouteID] = window
		}
		window.Requests += delta.Requests
		window.S1xx += delta.S1xx
		window.S2xx += delta.S2xx
		window.S3xx += delta.S3xx
		window.S4xx += delta.S4xx
		window.S5xx += delta.S5xx
		window.NoBackend += delta.NoBackend
		window.Bytes += delta.Bytes
		window.Latency.Merge(&delta.Latency)
	}
	return merged, nil
}

// routeWindows returns the stored rows of a window and the unwritten buckets
// that belong on top of them. The aggregator writes at the same second as the
// rules run. A flush between the two reads would count its minutes twice or
// not at all, so the reads are repeated until no flush came between them.
func (e *Engine) routeWindows(ctx context.Context, start, end time.Time) ([]store.RouteWindow, []aggregate.Delta, error) {
	if e.deltas == nil {
		rows, err := e.store.RouteWindows(ctx, start, end)
		return rows, nil, err
	}
	for {
		deltas, flushes := e.deltas.Deltas(start)
		rows, err := e.store.RouteWindows(ctx, start, end)
		if err != nil {
			return nil, nil, err
		}
		if e.deltas.Flushes() == flushes {
			return rows, deltas, nil
		}
	}
}

// topByErrors returns the path with the most 5xx responses per route.
func topByErrors(windows []store.PathWindowSummary) map[int64]pathTop {
	top := make(map[int64]pathTop)
	for _, window := range windows {
		current, ok := top[window.RouteID]
		if !ok || window.S5xx > current.s5xx {
			top[window.RouteID] = pathTop{path: window.Method + " " + window.Pattern, requests: window.Requests, s5xx: window.S5xx}
		}
	}
	return top
}

// topByLatency returns the path with the highest p95 per route among the
// paths with at least minRequests requests.
func topByLatency(windows []store.PathWindowSummary, minRequests int64) map[int64]pathTop {
	top := make(map[int64]pathTop)
	for _, window := range windows {
		if window.Requests < minRequests {
			continue
		}
		p95, _ := window.Latency.Percentile(95)
		current, ok := top[window.RouteID]
		if !ok || p95 > current.p95 {
			top[window.RouteID] = pathTop{path: window.Method + " " + window.Pattern, requests: window.Requests, p95: p95}
		}
	}
	return top
}

// readings evaluates every rule against the snapshot.
func (e *Engine) readings(now time.Time, s *snapshot) []reading {
	var readings []reading
	readings = append(readings, e.routeReadings(now, s)...)
	readings = append(readings, e.containerReadings(now, s)...)
	readings = append(readings, e.hostReadings(now, s)...)
	readings = append(readings, e.unitReadings(now, s)...)
	readings = append(readings, e.probeReadings(now, s)...)
	readings = append(readings, e.certReadings(now, s)...)
	readings = append(readings, e.peerReadings(now, s)...)
	readings = append(readings, e.sourceReadings(now, s)...)
	return readings
}

// routeReadings evaluates the route rules.
func (e *Engine) routeReadings(now time.Time, s *snapshot) []reading {
	var readings []reading
	routeIDs := make([]int64, 0, len(s.routes))
	for routeID, info := range s.routes {
		if e.routeIgnored(info.route.Name) {
			continue
		}
		routeIDs = append(routeIDs, routeID)
	}
	sort.Slice(routeIDs, func(i, j int) bool { return routeIDs[i] < routeIDs[j] })
	// A route that is down stays quiet for the error and latency rules.
	down := make(map[int64]bool)
	for _, routeID := range routeIDs {
		info := s.routes[routeID]
		window := s.windows[routeDownWindow][routeID]
		firing := window != nil && window.Requests >= routeDownMinRequests && window.NoBackend*2 >= window.Requests
		if firing {
			down[routeID] = true
		}
		readings = append(readings, reading{
			rule:         RuleRouteDown,
			subject:      info.route.Name,
			appID:        appIDOf(info.app),
			routeID:      idOf(routeID),
			severity:     store.SeverityCritical,
			firing:       firing,
			alerts:       alertsOf(info.app),
			summary:      "no healthy backend",
			details:      windowDetails(window, map[string]any{"domains": info.route.Domains}),
			resolveAfter: e.cfg.Rules.ResolveAfter,
		})
	}
	for _, routeID := range routeIDs {
		info := s.routes[routeID]
		minRate := e.cfg.Rules.ErrorsMinRate
		if info.app != nil && info.app.ErrorsMinRate != nil {
			minRate = *info.app.ErrorsMinRate
		}
		severity := store.SeverityWarning
		if info.app != nil && info.app.Critical {
			severity = store.SeverityCritical
		}
		readings = append(readings, e.routeErrorReading(info, s, minRate, severity, down[routeID]))
		slowMin := e.cfg.Rules.SlowMinP95
		if info.app != nil && info.app.SlowMinP95 != nil {
			slowMin = *info.app.SlowMinP95
		}
		readings = append(readings, e.routeSlowReading(info, s, slowMin, down[routeID]))
	}
	return readings
}

// routeErrorReading evaluates route.errors for one route.
func (e *Engine) routeErrorReading(info *routeInfo, s *snapshot, minRate config.Percent, severity store.Severity, down bool) reading {
	reading := reading{
		rule:         RuleRouteErrors,
		subject:      info.route.Name,
		appID:        appIDOf(info.app),
		routeID:      idOf(info.routeID),
		severity:     severity,
		alerts:       alertsOf(info.app),
		openAfter:    routeErrorsOpenAfter,
		resolveAfter: e.cfg.Rules.ResolveAfter,
		summary:      "5xx errors",
	}
	window := s.windows[routeErrorsWindow][info.routeID]
	if window == nil || down {
		return reading
	}
	requests := window.Requests
	rate := 0.0
	if requests > 0 {
		rate = float64(window.S5xx) / float64(requests)
	}
	baseline := 0.0
	baselineOK := true
	if computed, ok := s.baselines[info.routeID]; ok && computed.ErrorRate != nil && computed.DaysUsed >= store.BaselineMinDays {
		baseline = *computed.ErrorRate
		baselineOK = rate >= e.cfg.Rules.ErrorsFactor*baseline
	}
	reading.firing = requests >= int64(e.cfg.Rules.ErrorsMinRequests) && window.S5xx >= routeErrorsMinErrors &&
		rate*100 >= float64(minRate) && baselineOK
	reading.details = map[string]any{
		"requests": requests,
		"errors":   window.S5xx,
		"rate":     rate,
		"baseline": baseline,
		"factor":   e.cfg.Rules.ErrorsFactor,
		"min_rate": float64(minRate),
		"domains":  info.route.Domains,
	}
	if top, ok := s.pathErrors[info.routeID]; ok && top.s5xx > 0 {
		reading.details["path"] = top.path
		reading.details["path_errors"] = top.s5xx
		reading.details["path_requests"] = top.requests
	}
	return reading
}

// routeSlowReading evaluates route.slow for one route. It is a warning for
// critical apps too: a slow app still answers.
func (e *Engine) routeSlowReading(info *routeInfo, s *snapshot, minP95 time.Duration, down bool) reading {
	reading := reading{
		rule:         RuleRouteSlow,
		subject:      info.route.Name,
		appID:        appIDOf(info.app),
		routeID:      idOf(info.routeID),
		severity:     store.SeverityWarning,
		alerts:       alertsOf(info.app),
		openAfter:    routeSlowOpenAfter,
		resolveAfter: e.cfg.Rules.ResolveAfter,
		summary:      "slow responses",
	}
	window := s.windows[routeSlowWindow][info.routeID]
	if window == nil || down {
		return reading
	}
	p95, over := window.Latency.Percentile(95)
	baseline := 0.0
	baselineOK := true
	if computed, ok := s.baselines[info.routeID]; ok && computed.P95MS != nil && computed.DaysUsed >= store.BaselineMinDays {
		baseline = *computed.P95MS
		baselineOK = p95 >= e.cfg.Rules.SlowFactor*baseline
	}
	total := window.Latency.Count()
	long := window.Latency.CountAbove(float64(e.cfg.Rules.LongRequest) / float64(time.Millisecond))
	longShare := 0.0
	if total > 0 {
		longShare = float64(long) / float64(total) * 100
	}
	longLived := e.cfg.Rules.LongRequest > 0 && e.cfg.Rules.LongRequestShare > 0 &&
		total > 0 && longShare >= float64(e.cfg.Rules.LongRequestShare)
	reading.firing = total >= int64(e.cfg.Rules.SlowMinRequests) &&
		p95 >= float64(minP95)/float64(time.Millisecond) && baselineOK && !longLived
	reading.details = map[string]any{
		"requests":        total,
		"p95_ms":          p95,
		"over_60s":        over,
		"baseline_ms":     baseline,
		"factor":          e.cfg.Rules.SlowFactor,
		"min_p95_ms":      float64(minP95) / float64(time.Millisecond),
		"domains":         info.route.Domains,
		"long_lived":      longLived,
		"long_share":      longShare,
		"long_request_ms": float64(e.cfg.Rules.LongRequest) / float64(time.Millisecond),
	}
	if top, ok := s.pathSlow[info.routeID]; ok {
		reading.details["path"] = top.path
		reading.details["path_p95_ms"] = top.p95
		reading.details["path_requests"] = top.requests
	}
	return reading
}

// containerReadings evaluates the container rules.
func (e *Engine) containerReadings(now time.Time, s *snapshot) []reading {
	var readings []reading
	slotIDs := make([]int64, 0, len(s.slots))
	for slotID := range s.slots {
		slotIDs = append(slotIDs, slotID)
	}
	sort.Slice(slotIDs, func(i, j int) bool { return slotIDs[i] < slotIDs[j] })
	for _, slotID := range slotIDs {
		slot := s.slots[slotID]
		severity := store.SeverityWarning
		if slot.critical {
			severity = store.SeverityCritical
		}
		readings = append(readings, reading{
			rule:         RuleContainerUnhealthy,
			subject:      slot.subject,
			appID:        slot.appID,
			slotID:       idOf(slot.slotID),
			severity:     severity,
			firing:       slot.stateKnown && slot.running && slot.health == "unhealthy",
			alerts:       slot.alerts,
			openAfter:    unhealthyOpenAfter,
			resolveAfter: e.cfg.Rules.ResolveAfter,
			summary:      "health check failing",
			details:      map[string]any{"health": slot.health},
			unknown:      !slot.stateKnown,
		})
		readings = append(readings, e.memoryReading(slot, s))
		readings = append(readings, e.restartingReading(now, slot, s))
		readings = append(readings, e.stoppedReading(slot, s, severity))
	}
	return readings
}

// memoryReading evaluates container.memory for one slot.
func (e *Engine) memoryReading(slot *slotInfo, s *snapshot) reading {
	reading := reading{
		rule:         RuleContainerMemory,
		subject:      slot.subject,
		appID:        slot.appID,
		slotID:       idOf(slot.slotID),
		severity:     store.SeverityWarning,
		alerts:       slot.alerts,
		openAfter:    memoryOpenAfter,
		resolveAfter: e.cfg.Rules.ResolveAfter,
		summary:      "memory near the limit",
	}
	sample, ok := s.slotSamples[slot.slotID]
	if !ok || sample.MemLimitBytes == nil || *sample.MemLimitBytes == 0 {
		return reading
	}
	usage := float64(sample.MemBytes) / float64(*sample.MemLimitBytes) * 100
	reading.firing = usage >= float64(e.cfg.Rules.MemoryLimitWarn)
	reading.details = map[string]any{
		"used_bytes":  sample.MemBytes,
		"limit_bytes": *sample.MemLimitBytes,
		"usage":       usage,
		"threshold":   float64(e.cfg.Rules.MemoryLimitWarn),
	}
	return reading
}

// restartingReading evaluates container.restarting for one slot.
func (e *Engine) restartingReading(now time.Time, slot *slotInfo, s *snapshot) reading {
	reading := reading{
		rule:         RuleContainerRestarting,
		subject:      slot.subject,
		appID:        slot.appID,
		slotID:       idOf(slot.slotID),
		severity:     store.SeverityCritical,
		alerts:       slot.alerts,
		resolveAfter: crashLoopResolveAfter,
		summary:      "container restarting",
	}
	var crashes []crashData
	for _, event := range s.crashes[slot.slotID] {
		if event.TS.Before(now.Add(-e.cfg.Rules.CrashLoopWindow)) {
			continue
		}
		crashes = append(crashes, decodeCrash(event))
	}
	reading.firing = len(crashes) >= e.cfg.Rules.CrashLoopCrashes
	details := map[string]any{"crashes": len(crashes)}
	if len(crashes) > 0 {
		latest := crashes[len(crashes)-1]
		details["last_exit_code"], details["oom"] = latest.ExitCode, latest.OOM
	}
	reading.details = details
	return reading
}

// stoppedReading evaluates container.stopped for one slot: its last run ended
// in a crash and nothing started it again. A container that ran again after
// the crash and was then stopped on purpose is not down because of the crash.
// The crash is only read for crashLookback, so an open incident stays open for
// as long as the container exists and does not run.
func (e *Engine) stoppedReading(slot *slotInfo, s *snapshot, severity store.Severity) reading {
	reading := reading{
		rule:         RuleContainerStopped,
		subject:      slot.subject,
		appID:        slot.appID,
		slotID:       idOf(slot.slotID),
		severity:     severity,
		alerts:       slot.alerts,
		openAfter:    stoppedOpenAfter,
		resolveAfter: 0,
		summary:      "container stopped after a crash",
		unknown:      !slot.stateKnown,
	}
	if !slot.stateKnown {
		return reading
	}
	var last *store.Event
	for i := range s.crashes[slot.slotID] {
		event := &s.crashes[slot.slotID][i]
		// Docker reports some event times in whole seconds.
		if event.TS.Before(slot.startedAt.Truncate(time.Second)) {
			continue
		}
		last = event
	}
	_, open := s.open[store.IncidentKey{Rule: RuleContainerStopped, Subject: slot.subject}]
	reading.firing = !slot.running && (last != nil || open && slot.state != "")
	reading.details = map[string]any{"running": slot.running, "state": slot.state}
	if last != nil {
		crash := decodeCrash(*last)
		reading.details["exit_code"], reading.details["oom"] = crash.ExitCode, crash.OOM
		reading.details["crashed_at"] = last.TS
	}
	return reading
}

// crashData is what a crash event records about the exit.
type crashData struct {
	ExitCode int  `json:"exit_code"`
	OOM      bool `json:"oom"`
}

// decodeCrash returns what a crash event recorded. A crash without readable
// data is still a crash, so it counts with an exit code of 0.
func decodeCrash(event store.Event) crashData {
	var data crashData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return crashData{}
	}
	return data
}

// windowDetails describes a route window for an incident.
func windowDetails(window *store.RouteWindow, extra map[string]any) map[string]any {
	details := map[string]any{"requests": int64(0), "no_backend": int64(0)}
	if window != nil {
		details["requests"] = window.Requests
		details["no_backend"] = window.NoBackend
	}
	for key, value := range extra {
		details[key] = value
	}
	return details
}

// routeIgnored reports whether a route is the catch-all, the synthetic
// unrouted route, or matches RAEDAR_ROUTE_IGNORE. Their traffic is recorded
// and visible in the UI but never creates a page.
func (e *Engine) routeIgnored(name string) bool {
	if discovery.IsCatchAllRoute(name) {
		return true
	}
	for _, pattern := range e.cfg.Rules.RouteIgnore {
		if ok, err := path.Match(pattern, name); err == nil && ok {
			return true
		}
	}
	return false
}

// appIDOf returns the app ID of an app, nil when it is unknown.
func appIDOf(app *discovery.App) *int64 {
	if app == nil || app.ID == 0 {
		return nil
	}
	id := app.ID
	return &id
}

// alertsOf reports whether messages are allowed for an app; an app that is
// not known keeps its incidents quiet.
func alertsOf(app *discovery.App) bool {
	return app != nil && app.Alerts
}

// idOf returns a pointer to an ID.
func idOf(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

// probeReadings evaluates probe.failed for every route with an active-check
// verdict. The verdict already carries the debouncing (several failures to
// fail, several successes to recover), so a failing verdict fires at once and
// a healthy one resolves at once. Routes without a verdict, and unknown ones,
// produce no reading and therefore neither open nor keep an incident.
func (e *Engine) probeReadings(now time.Time, s *snapshot) []reading {
	var readings []reading
	routeIDs := make([]int64, 0, len(s.probes))
	for routeID := range s.probes {
		routeIDs = append(routeIDs, routeID)
	}
	sort.Slice(routeIDs, func(i, j int) bool { return routeIDs[i] < routeIDs[j] })
	for _, routeID := range routeIDs {
		info, ok := s.routes[routeID]
		if !ok || e.routeIgnored(info.route.Name) {
			continue
		}
		state := s.probes[routeID]
		if state.State == store.ProbeUnknown {
			continue
		}
		failing := state.State == store.ProbeUnhealthy || state.State == store.ProbeUnreachable
		severity := store.SeverityWarning
		if info.app != nil && info.app.Critical {
			severity = store.SeverityCritical
		}
		details := map[string]any{
			"state": state.State, "target": state.Target, "since": state.Since,
			"checked_at": state.LastChecked, "domains": info.route.Domains,
		}
		if state.StatusCode != nil {
			details["status"] = *state.StatusCode
		}
		if state.Error != "" {
			details["error"] = state.Error
		}
		readings = append(readings, reading{
			rule:     RuleProbeFailed,
			subject:  info.route.Name,
			appID:    appIDOf(info.app),
			routeID:  idOf(routeID),
			severity: severity,
			firing:   failing,
			alerts:   alertsOf(info.app),
			summary:  "availability check " + state.State,
			details:  details,
		})
	}
	return readings
}
