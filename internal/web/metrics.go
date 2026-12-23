package web

import "github.com/mmrzaf/raedar/internal/store"

// aggregation is how a metric's hourly values combine into a day.
type aggregation int

const (
	// aggregateMean averages the values; right for rates, gauges and latency.
	aggregateMean aggregation = iota
	// aggregateSum adds the values; right for counts and traffic volumes.
	aggregateSum
	// aggregateMax takes the highest value; right for fill levels.
	aggregateMax
)

// metric is one measurable thing of a bin type: its name, unit, how to read it
// from a bin, how its hourly values combine into a day, and whether the
// patterns view offers it.
type metric[B any] struct {
	name    string
	unit    string
	daily   aggregation
	pattern bool
	// value returns the metric of a bin; ok is false when the bin holds no data
	// for it, for example the latency of a minute without requests.
	value func(B) (value float64, ok bool)
	// basis, for a rate or a percentile, returns how many requests the value
	// rests on, so a reader can tell 1 failure of 1 from 300 of 300.
	basis func(B) int64
}

// always wraps a reading that every bin has.
func always[B any](read func(B) float64) func(B) (float64, bool) {
	return func(bin B) (float64, bool) { return read(bin), true }
}

// known adapts a value that can be missing from a bin.
func known[B any, N int64 | float64](value func(B) *N) func(B) (float64, bool) {
	return func(bin B) (float64, bool) {
		if v := value(bin); v != nil {
			return float64(*v), true
		}
		return 0, false
	}
}

// percentile returns the latency metric of a route bin at percent.
func percentile(percent float64) func(store.RouteBin) (float64, bool) {
	return func(bin store.RouteBin) (float64, bool) {
		latency := percentileOf(&bin.Latency, percent)
		return latency.MS, latency.Known
	}
}

// routeRequests is the basis of the rates and percentiles of a route bin.
func routeRequests(bin store.RouteBin) int64 { return bin.Requests }

// The metric registry: the single place that says what can be charted.
var (
	routeMetrics = []metric[store.RouteBin]{
		{name: "requests", unit: "count", daily: aggregateSum, pattern: true, value: always(func(b store.RouteBin) float64 { return float64(b.Requests) })},
		{name: "error_rate", unit: "percent", pattern: true, basis: routeRequests, value: func(b store.RouteBin) (float64, bool) {
			if b.Requests == 0 {
				return 0, false
			}
			return 100 * float64(b.S5xx) / float64(b.Requests), true
		}},
		{name: "p95", unit: "ms", pattern: true, basis: routeRequests, value: percentile(95)},
		{name: "p50", unit: "ms", pattern: true, basis: routeRequests, value: percentile(50)},
		{name: "p99", unit: "ms", pattern: true, basis: routeRequests, value: percentile(99)},
		{name: "2xx", unit: "count", daily: aggregateSum, value: always(func(b store.RouteBin) float64 { return float64(b.S2xx) })},
		{name: "3xx", unit: "count", daily: aggregateSum, value: always(func(b store.RouteBin) float64 { return float64(b.S3xx) })},
		{name: "4xx", unit: "count", daily: aggregateSum, value: always(func(b store.RouteBin) float64 { return float64(b.S4xx) })},
		{name: "5xx", unit: "count", daily: aggregateSum, value: always(func(b store.RouteBin) float64 { return float64(b.S5xx) })},
		{name: "bytes", unit: "bytes", daily: aggregateSum, value: always(func(b store.RouteBin) float64 { return float64(b.Bytes) })},
	}
	slotMetrics = []metric[store.SlotBin]{
		{name: "cpu", unit: "millicores", pattern: true, value: known(func(b store.SlotBin) *float64 { return b.CPUAvg })},
		{name: "memory", unit: "bytes", pattern: true, value: always(func(b store.SlotBin) float64 { return b.MemAvg })},
		{name: "net_rx", unit: "bytes", daily: aggregateSum, pattern: true, value: known(func(b store.SlotBin) *int64 { return b.NetRx })},
		{name: "net_tx", unit: "bytes", daily: aggregateSum, pattern: true, value: known(func(b store.SlotBin) *int64 { return b.NetTx })},
		{name: "cpu_max", unit: "millicores", value: known(func(b store.SlotBin) *float64 { return b.CPUMax })},
		{name: "memory_max", unit: "bytes", value: always(func(b store.SlotBin) float64 { return b.MemMax })},
	}
	hostMetrics = []metric[store.HostBin]{
		{name: "cpu", unit: "percent", pattern: true, value: always(func(b store.HostBin) float64 { return b.CPUAvg })},
		{name: "load1", unit: "load", pattern: true, value: always(func(b store.HostBin) float64 { return b.Load1Avg })},
		{name: "memory", unit: "bytes", pattern: true, value: always(func(b store.HostBin) float64 { return b.MemAvailableAvg })},
		{name: "swap", unit: "bytes", pattern: true, value: always(func(b store.HostBin) float64 { return b.SwapUsedAvg })},
		{name: "memory_min", unit: "bytes", value: always(func(b store.HostBin) float64 { return b.MemAvailableMin })},
	}
	diskMetrics = []metric[store.DiskBin]{
		{name: "used", unit: "percent", daily: aggregateMax, pattern: true, value: func(b store.DiskBin) (float64, bool) {
			// Like the rules and the host strip: the blocks reserved for
			// root count as neither used nor free.
			total := b.UsedBytesMax + b.AvailBytesMin
			if total <= 0 {
				return 0, false
			}
			return 100 * float64(b.UsedBytesMax) / float64(total), true
		}},
		{name: "inodes", unit: "count", daily: aggregateMax, pattern: true, value: always(func(b store.DiskBin) float64 { return float64(b.InodesUsedMax) })},
		{name: "used_bytes", unit: "bytes", daily: aggregateMax, value: always(func(b store.DiskBin) float64 { return float64(b.UsedBytesMax) })},
		{name: "free", unit: "bytes", value: always(func(b store.DiskBin) float64 { return float64(b.AvailBytesMin) })},
	}
)

// resourceMetric is one measurable thing of the combined containers of apps.
type resourceMetric struct {
	name  string
	unit  string
	daily aggregation
	// value returns the metric of a bin; ok is false when the bin does not
	// carry it, for example the container count of hourly data.
	value func(store.ResourceBin) (value float64, ok bool)
}

// The resource metrics of the apps kind. Gauges are the sum over the apps'
// containers; traffic is a sum over time.
var appsResourceMetrics = []resourceMetric{
	{name: "cpu", unit: "millicores", value: known(func(b store.ResourceBin) *float64 { return b.CPU })},
	{name: "memory", unit: "bytes", value: func(b store.ResourceBin) (float64, bool) { return b.Memory, true }},
	{name: "net_rx", unit: "bytes", daily: aggregateSum, value: known(func(b store.ResourceBin) *int64 { return b.NetRx })},
	{name: "net_tx", unit: "bytes", daily: aggregateSum, value: known(func(b store.ResourceBin) *int64 { return b.NetTx })},
	{name: "containers", unit: "count", value: func(b store.ResourceBin) (float64, bool) { return b.Running, b.HasRunning }},
}

// findResource returns the resource metric with this name.
func findResource(name string) (resourceMetric, bool) {
	for _, candidate := range appsResourceMetrics {
		if candidate.name == name {
			return candidate, true
		}
	}
	return resourceMetric{}, false
}

// find returns the metric with this name.
func find[B any](metrics []metric[B], name string) (metric[B], bool) {
	for _, candidate := range metrics {
		if candidate.name == name {
			return candidate, true
		}
	}
	return metric[B]{}, false
}

// metricExists reports whether the kind has a metric with this name.
func metricExists(kind subjectKind, name string) bool {
	switch kind {
	case subjectApp, subjectRoute:
		_, ok := find(routeMetrics, name)
		return ok
	case subjectApps:
		if _, ok := find(routeMetrics, name); ok {
			return true
		}
		_, ok := findResource(name)
		return ok
	case subjectSlot:
		_, ok := find(slotMetrics, name)
		return ok
	case subjectHost:
		_, ok := find(hostMetrics, name)
		return ok
	case subjectDisk:
		_, ok := find(diskMetrics, name)
		return ok
	}
	return false
}

// patternMetricNames returns the metrics the patterns view offers for a kind,
// in display order.
func patternMetricNames(kind subjectKind) []string {
	var names []string
	collect := func(name string, offered bool) {
		if offered {
			names = append(names, name)
		}
	}
	switch kind {
	case subjectApp, subjectRoute:
		for _, m := range routeMetrics {
			collect(m.name, m.pattern)
		}
	case subjectSlot:
		for _, m := range slotMetrics {
			collect(m.name, m.pattern)
		}
	case subjectHost:
		for _, m := range hostMetrics {
			collect(m.name, m.pattern)
		}
	case subjectDisk:
		for _, m := range diskMetrics {
			collect(m.name, m.pattern)
		}
	}
	return names
}

// dailyAggregation returns how the hourly values of a metric combine into a day.
func dailyAggregation(ref seriesRef) aggregation {
	switch ref.Kind {
	case subjectApp, subjectRoute:
		m, _ := find(routeMetrics, ref.Metric)
		return m.daily
	case subjectApps:
		if m, ok := findResource(ref.Metric); ok {
			return m.daily
		}
		m, _ := find(routeMetrics, ref.Metric)
		return m.daily
	case subjectSlot:
		m, _ := find(slotMetrics, ref.Metric)
		return m.daily
	case subjectHost:
		m, _ := find(hostMetrics, ref.Metric)
		return m.daily
	case subjectDisk:
		m, _ := find(diskMetrics, ref.Metric)
		return m.daily
	}
	return aggregateMean
}
