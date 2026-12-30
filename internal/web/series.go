package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/aggregate"
	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

// maxSeriesPerRequest bounds how many series one request may ask for.
const maxSeriesPerRequest = 20

// maxAppsPerSeries bounds how many apps one combined series may add up.
const maxAppsPerSeries = 12

// subjectKind is what a series measures.
type subjectKind string

const (
	subjectApp subjectKind = "app"
	// subjectApps is the combination of several apps; its subject is the
	// comma-separated app names. Request metrics are summed over the apps'
	// routes and histograms merged; resource metrics are summed over their
	// containers.
	subjectApps  subjectKind = "apps"
	subjectRoute subjectKind = "route"
	subjectSlot  subjectKind = "slot"
	subjectHost  subjectKind = "host"
	subjectDisk  subjectKind = "disk"
)

// valid reports whether k is one of the known kinds.
func (k subjectKind) valid() bool {
	switch k {
	case subjectApp, subjectApps, subjectRoute, subjectSlot, subjectHost, subjectDisk:
		return true
	}
	return false
}

// seriesRef names one series: a metric of a subject. The subject is the app,
// route or disk name, the slot ID for a slot, and empty for the host. The
// wire form is kind/subject/metric with every part percent-escaped, so names
// may contain any character.
type seriesRef struct {
	Kind    subjectKind
	Subject string
	Metric  string
}

// String returns the wire form of the reference.
func (r seriesRef) String() string {
	return strings.Join([]string{string(r.Kind), url.PathEscape(r.Subject), url.PathEscape(r.Metric)}, "/")
}

// errBadSeries marks a malformed or unknown series reference, which is the
// caller's mistake.
var errBadSeries = errors.New("bad series reference")

// errUnknownSubject marks a reference to an app, route, slot or disk that
// does not exist.
var errUnknownSubject = errors.New("unknown subject")

// parseSeriesRef parses the wire form of a series reference and checks the
// kind and the metric against the registry.
func parseSeriesRef(raw string) (seriesRef, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 3 {
		return seriesRef{}, fmt.Errorf("%w %q: want kind/subject/metric", errBadSeries, raw)
	}
	subject, err := url.PathUnescape(parts[1])
	if err != nil {
		return seriesRef{}, fmt.Errorf("%w %q: %v", errBadSeries, raw, err)
	}
	metric, err := url.PathUnescape(parts[2])
	if err != nil {
		return seriesRef{}, fmt.Errorf("%w %q: %v", errBadSeries, raw, err)
	}
	ref := seriesRef{Kind: subjectKind(parts[0]), Subject: subject, Metric: metric}
	if !ref.Kind.valid() {
		return seriesRef{}, fmt.Errorf("%w %q: unknown kind %q", errBadSeries, raw, parts[0])
	}
	if !metricExists(ref.Kind, ref.Metric) {
		return seriesRef{}, fmt.Errorf("%w %q: %s has no metric %q", errBadSeries, raw, ref.Kind, ref.Metric)
	}
	return ref, nil
}

// seriesRange parses the range parameters of a series request.
func seriesRange(values url.Values) (store.Range, error) {
	from, okFrom := parseTime(values.Get("from"))
	to, okTo := parseTime(values.Get("to"))
	if !okFrom || !okTo {
		return store.Range{}, fmt.Errorf("from and to must be Unix seconds or RFC3339 times")
	}
	if !to.After(from) {
		return store.Range{}, fmt.Errorf("to must be after from")
	}
	points := parseInt(values.Get("points"), store.DefaultPoints)
	if points < 10 || points > 5000 {
		return store.Range{}, fmt.Errorf("points must be between 10 and 5000")
	}
	return store.Range{From: from, To: to, Points: points}, nil
}

// seriesPoint is one timestamped value. Value is nil when the bin has no data
// for the metric, for example the latency of a minute without requests, so
// charts show a gap instead of a misleading zero.
type seriesPoint struct {
	TS    int64
	Value *float64
	// Basis is how many requests a rate or percentile rests on; nil for
	// other metrics.
	Basis *int64
}

// newSeriesPoint returns the point of a bin; valid reports whether the bin has data.
func newSeriesPoint(at time.Time, value float64, valid bool) seriesPoint {
	point := seriesPoint{TS: at.Unix()}
	if valid {
		point.Value = &value
	}
	return point
}

// MarshalJSON encodes the point as [timestamp, value] with null for a gap,
// and [timestamp, value, basis] when the value rests on a number of requests.
func (p seriesPoint) MarshalJSON() ([]byte, error) {
	if p.Basis != nil {
		return json.Marshal([3]any{p.TS, p.Value, *p.Basis})
	}
	return json.Marshal([2]any{p.TS, p.Value})
}

// seriesAnswer is one series in the API response.
type seriesAnswer struct {
	// Series is the wire form of the reference that was asked for.
	Series string `json:"series"`
	// Metric is the metric name, for labeling.
	Metric string `json:"metric"`
	// Label names the subject: the slot key, app, route or disk name.
	Label  string        `json:"label"`
	Unit   string        `json:"unit"`
	Points []seriesPoint `json:"points"`
}

// seriesResponse is the body of /api/series.
type seriesResponse struct {
	From   time.Time      `json:"from"`
	To     time.Time      `json:"to"`
	Bin    int64          `json:"bin_seconds"`
	Source string         `json:"source"`
	Series []seriesAnswer `json:"series"`
}

// seriesAPI returns the series named by the repeated series parameter.
func (s *Server) seriesAPI(w http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	raw := query["series"]
	if len(raw) == 0 {
		badRequest(w, "series is required")
		return
	}
	if len(raw) > maxSeriesPerRequest {
		badRequest(w, fmt.Sprintf("at most %d series are allowed", maxSeriesPerRequest))
		return
	}
	timeRange, err := seriesRange(query)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	refs := make([]seriesRef, 0, len(raw))
	for _, item := range raw {
		ref, err := parseSeriesRef(item)
		if err != nil {
			badRequest(w, err.Error())
			return
		}
		refs = append(refs, ref)
	}
	source, bin := store.Resolution(timeRange, s.cfg.Retention.Minute, s.clock.Now())
	answer := seriesResponse{From: timeRange.From, To: timeRange.To, Bin: int64(bin / time.Second), Source: string(source)}
	model := s.model.Model()
	for _, ref := range refs {
		series, err := s.series(request.Context(), model, ref, timeRange, source, bin, true)
		if err != nil {
			s.seriesError(w, ref, err)
			return
		}
		answer.Series = append(answer.Series, series)
	}
	writeJSON(w, answer)
}

// seriesError answers a failed series read: 400 for a bad reference, 404 for
// an unknown subject, 500 for everything else.
func (s *Server) seriesError(w http.ResponseWriter, ref seriesRef, err error) {
	switch {
	case errors.Is(err, errBadSeries):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, errUnknownSubject):
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.logger.Error("read series", "series", ref.String(), "error", err)
	http.Error(w, "cannot read the series", http.StatusInternalServerError)
}

// series reads one series. With every, it has a point for every bin of the
// range, as a chart needs; without, only for the bins with rows, as the
// patterns need to tell a quiet hour from one before any data.
func (s *Server) series(ctx context.Context, model *discovery.Model, ref seriesRef, timeRange store.Range, source store.RangeSource, bin time.Duration, every bool) (seriesAnswer, error) {
	answer := seriesAnswer{Series: ref.String(), Metric: ref.Metric, Label: ref.Subject, Points: []seriesPoint{}}
	switch ref.Kind {
	case subjectApp, subjectRoute:
		m, _ := find(routeMetrics, ref.Metric)
		answer.Unit = m.unit
		routeIDs, err := routeIDs(model, ref)
		if err != nil {
			return answer, err
		}
		bins, err := s.store.RouteSeries(ctx, routeIDs, timeRange, source, bin)
		if err != nil {
			return answer, err
		}
		answer.Points = routePoints(timeRange, bin, bins, m, every, aggregate.WrittenUntil(s.clock.Now()))
	case subjectApps:
		return s.appsSeries(ctx, model, ref, timeRange, source, bin, every)
	case subjectSlot:
		m, _ := find(slotMetrics, ref.Metric)
		answer.Unit = m.unit
		slot, err := resolveSlot(model, ref.Subject)
		if err != nil {
			return answer, err
		}
		answer.Label = slot.Key
		bins, err := s.store.SlotSeries(ctx, []int64{slot.ID}, timeRange, source, bin)
		if err != nil {
			return answer, err
		}
		answer.Points = sampledPoints(timeRange, bin, bins, func(b store.SlotBin) time.Time { return b.TS }, m.value, every)
	case subjectHost:
		m, _ := find(hostMetrics, ref.Metric)
		answer.Unit = m.unit
		answer.Label = s.cfg.HostName
		bins, err := s.store.HostSeries(ctx, timeRange, source, bin)
		if err != nil {
			return answer, err
		}
		answer.Points = sampledPoints(timeRange, bin, bins, func(b store.HostBin) time.Time { return b.TS }, m.value, every)
	case subjectDisk:
		if !s.knownDisk(ref.Subject) {
			return answer, fmt.Errorf("%w: disk %q", errUnknownSubject, ref.Subject)
		}
		m, _ := find(diskMetrics, ref.Metric)
		answer.Unit = m.unit
		bins, err := s.store.DiskSeries(ctx, []string{ref.Subject}, timeRange, source, bin)
		if err != nil {
			return answer, err
		}
		answer.Points = sampledPoints(timeRange, bin, bins, func(b store.DiskBin) time.Time { return b.TS }, m.value, every)
	}
	return answer, nil
}

// knownDisk reports whether a disk name is configured for monitoring.
func (s *Server) knownDisk(name string) bool {
	for _, disk := range s.cfg.Host.Disks {
		if disk.Name == name {
			return true
		}
	}
	return false
}

// routeIDs resolves the routes of an app or route reference.
func routeIDs(model *discovery.Model, ref seriesRef) ([]int64, error) {
	if ref.Kind == subjectRoute {
		route, ok := model.Routes[ref.Subject]
		if !ok {
			return nil, fmt.Errorf("%w: route %q", errUnknownSubject, ref.Subject)
		}
		return []int64{route.ID}, nil
	}
	app, ok := model.Apps[ref.Subject]
	if !ok {
		return nil, fmt.Errorf("%w: app %q", errUnknownSubject, ref.Subject)
	}
	ids := make([]int64, 0, len(app.Routes))
	for _, route := range app.Routes {
		ids = append(ids, route.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// resolveSlot finds the slot whose ID is the subject of a slot reference.
func resolveSlot(model *discovery.Model, subject string) (*discovery.Slot, error) {
	id, err := strconv.ParseInt(subject, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: slot %q is not a slot ID", errBadSeries, subject)
	}
	for _, app := range model.Apps {
		for _, slot := range app.Slots {
			if slot.ID == id {
				return slot, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: slot %d", errUnknownSubject, id)
}

// splitApps splits the subject of an apps reference into app names.
func splitApps(subject string) []string {
	var names []string
	for _, name := range strings.Split(subject, ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// appsSeries reads a metric of several apps combined. Request metrics are
// computed from the summed counters and merged latency histograms of all the
// apps' routes, so an error rate is total errors over total requests and a
// percentile comes from the merged histogram. Resource metrics add the
// containers' values at each sample time.
func (s *Server) appsSeries(ctx context.Context, model *discovery.Model, ref seriesRef, timeRange store.Range, source store.RangeSource, bin time.Duration, every bool) (seriesAnswer, error) {
	answer := seriesAnswer{Series: ref.String(), Metric: ref.Metric, Label: ref.Subject, Points: []seriesPoint{}}
	names := splitApps(ref.Subject)
	if len(names) == 0 || len(names) > maxAppsPerSeries {
		return answer, fmt.Errorf("%w %q: want between 1 and %d app names", errBadSeries, ref.Subject, maxAppsPerSeries)
	}
	var routeIDs, slotIDs []int64
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		app, ok := model.Apps[name]
		if !ok {
			return answer, fmt.Errorf("%w: app %q", errUnknownSubject, name)
		}
		for _, route := range app.Routes {
			if route.ID != 0 {
				routeIDs = append(routeIDs, route.ID)
			}
		}
		for _, slot := range app.Slots {
			if slot.ID != 0 {
				slotIDs = append(slotIDs, slot.ID)
			}
		}
	}
	sort.Slice(routeIDs, func(i, j int) bool { return routeIDs[i] < routeIDs[j] })
	sort.Slice(slotIDs, func(i, j int) bool { return slotIDs[i] < slotIDs[j] })
	if m, ok := findResource(ref.Metric); ok {
		answer.Unit = m.unit
		bins, err := s.store.ResourceSeries(ctx, slotIDs, timeRange, source, bin)
		if err != nil {
			return answer, err
		}
		answer.Points = sampledPoints(timeRange, bin, bins, func(b store.ResourceBin) time.Time { return b.TS }, m.value, every)
		return answer, nil
	}
	m, _ := find(routeMetrics, ref.Metric)
	answer.Unit = m.unit
	bins, err := s.store.RouteSeries(ctx, routeIDs, timeRange, source, bin)
	if err != nil {
		return answer, err
	}
	answer.Points = routePoints(timeRange, bin, bins, m, every, aggregate.WrittenUntil(s.clock.Now()))
	return answer, nil
}

// binStarts returns the bins a series has points for: with every, the start
// of every bin of the range, aligned like the store's date_bin on the range
// start; otherwise the bins that have rows.
func binStarts[B any](timeRange store.Range, bin time.Duration, bins []B, at func(B) time.Time, every bool) []time.Time {
	var starts []time.Time
	if !every {
		for _, entry := range bins {
			starts = append(starts, at(entry))
		}
		return starts
	}
	for start := timeRange.From; start.Before(timeRange.To); start = start.Add(bin) {
		starts = append(starts, start)
	}
	return starts
}

// routePoints returns one point per bin of the range. A bin without rows had
// no requests: its counts are zero and its rates and latencies have no value,
// so a chart drops to zero or leaves a gap instead of drawing a line across
// the idle time. After written nothing is in the database yet, so a bin
// without rows has no value there and the chart ends instead of dropping.
func routePoints(timeRange store.Range, bin time.Duration, bins []store.RouteBin, m metric[store.RouteBin], every bool, written time.Time) []seriesPoint {
	byStart := make(map[int64]store.RouteBin, len(bins))
	for _, entry := range bins {
		byStart[entry.TS.Unix()] = entry
	}
	starts := binStarts(timeRange, bin, bins, func(b store.RouteBin) time.Time { return b.TS }, every)
	points := make([]seriesPoint, 0, len(starts))
	for _, start := range starts {
		entry, ok := byStart[start.Unix()]
		if !ok {
			if start.Add(bin).After(written) {
				points = append(points, seriesPoint{TS: start.Unix()})
				continue
			}
			entry = store.RouteBin{TS: start}
		}
		value, valid := m.value(entry)
		point := newSeriesPoint(start, value, valid)
		if valid && m.basis != nil {
			basis := m.basis(entry)
			point.Basis = &basis
		}
		points = append(points, point)
	}
	return points
}

// sampledPoints returns one point per bin of the range for sampled data. A
// bin without a sample has no value, so a chart leaves a gap where nothing
// was measured.
func sampledPoints[B any](timeRange store.Range, bin time.Duration, bins []B, at func(B) time.Time, value func(B) (float64, bool), every bool) []seriesPoint {
	byStart := make(map[int64]B, len(bins))
	for _, entry := range bins {
		byStart[at(entry).Unix()] = entry
	}
	starts := binStarts(timeRange, bin, bins, at, every)
	points := make([]seriesPoint, 0, len(starts))
	for _, start := range starts {
		entry, ok := byStart[start.Unix()]
		if !ok {
			points = append(points, seriesPoint{TS: start.Unix()})
			continue
		}
		v, valid := value(entry)
		points = append(points, newSeriesPoint(start, v, valid))
	}
	return points
}
