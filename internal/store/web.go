package store

import (
	"context"
	"fmt"
	"time"
)

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping PostgreSQL: %w", err)
	}
	return nil
}

// eventColumns are the columns scanEvents reads, in order.
const eventColumns = `id, ts, kind, severity, app_id, slot_id, route_id, subject, title, data, parent_id`

// AllEvents returns the events in a time range that stand on their own, newest
// first, each with its steps.
func (s *Store) AllEvents(ctx context.Context, from, to time.Time) ([]Event, error) {
	events, err := s.scanEvents(ctx, `select `+eventColumns+`
		from events where ts >= $1 and ts < $2 and parent_id is null order by ts desc, id desc`, from, to)
	if err != nil {
		return nil, err
	}
	return s.withSteps(ctx, events)
}

// LatestEvents returns the newest events that stand on their own, newest
// first, each with its steps.
func (s *Store) LatestEvents(ctx context.Context, limit int) ([]Event, error) {
	events, err := s.scanEvents(ctx, `select `+eventColumns+`
		from events where parent_id is null order by ts desc, id desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	return s.withSteps(ctx, events)
}

// withSteps fills the steps of events.
func (s *Store) withSteps(ctx context.Context, events []Event) ([]Event, error) {
	ids := make([]int64, 0, len(events))
	for _, event := range events {
		if event.Kind == EventDeploy || event.Kind == EventRecreated {
			ids = append(ids, event.ID)
		}
	}
	if len(ids) == 0 {
		return events, nil
	}
	steps, err := s.scanEvents(ctx, `select `+eventColumns+`
		from events where parent_id = any($1) order by ts, id`, ids)
	if err != nil {
		return nil, err
	}
	index := make(map[int64]int, len(events))
	for i, event := range events {
		index[event.ID] = i
	}
	for _, step := range steps {
		parent := &events[index[*step.ParentID]]
		parent.Steps = append(parent.Steps, step)
	}
	return events, nil
}

// scanEvents runs a query that selects eventColumns and returns its rows.
func (s *Store) scanEvents(ctx context.Context, sql string, args ...any) ([]Event, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var event Event
		if err := rows.Scan(&event.ID, &event.TS, &event.Kind, &event.Severity, &event.AppID, &event.SlotID,
			&event.RouteID, &event.Subject, &event.Title, &event.Data, &event.ParentID); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	return events, nil
}

// TableSize is the disk usage of one table.
type TableSize struct {
	// Name is the table name.
	Name string
	// Bytes is the table size including its indexes.
	Bytes int64
}

// TableSizes returns the size of every table in the current schema.
func (s *Store) TableSizes(ctx context.Context) ([]TableSize, error) {
	rows, err := s.pool.Query(ctx, `
		select relname, pg_total_relation_size(c.oid)
		from pg_class c
		join pg_namespace n on n.oid = c.relnamespace
		where n.nspname = current_schema() and c.relkind = 'r'
		order by relname`)
	if err != nil {
		return nil, fmt.Errorf("read table sizes: %w", err)
	}
	defer rows.Close()
	var sizes []TableSize
	for rows.Next() {
		var size TableSize
		if err := rows.Scan(&size.Name, &size.Bytes); err != nil {
			return nil, fmt.Errorf("scan table size: %w", err)
		}
		sizes = append(sizes, size)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read table sizes: %w", err)
	}
	return sizes, nil
}

// AppMinuteStats sums the minute data of every app that had requests in a
// range, by app ID.
func (s *Store) AppMinuteStats(ctx context.Context, from, to time.Time) (map[int64]AppDayStats, error) {
	rows, err := s.pool.Query(ctx, `
		select r.app_id, sum(rm.requests), sum(rm.s5xx), raedar_hist_sum(rm.latency)
		from route_minute rm
		join routes r on r.id = rm.route_id
		where r.app_id is not null and rm.ts >= $1 and rm.ts < $2
		group by r.app_id`, from, to)
	if err != nil {
		return nil, fmt.Errorf("read app minute stats: %w", err)
	}
	defer rows.Close()
	stats := make(map[int64]AppDayStats)
	for rows.Next() {
		var (
			entry     AppDayStats
			histogram []int32
		)
		if err := rows.Scan(&entry.AppID, &entry.Requests, &entry.S5xx, &histogram); err != nil {
			return nil, fmt.Errorf("scan app minute stats: %w", err)
		}
		if entry.Latency, err = LoadHistogram(histogram); err != nil {
			return nil, fmt.Errorf("read app minute stats: %w", err)
		}
		stats[entry.AppID] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read app minute stats: %w", err)
	}
	return stats, nil
}

// AppHourlyRequests returns the requests per local hour since from for every
// app, by app ID. It reads the minute rows, so the current hour and hours the
// rollup has not reached yet are included.
func (s *Store) AppHourlyRequests(ctx context.Context, from time.Time, location *time.Location) (map[int64]map[time.Time]int64, error) {
	rows, err := s.pool.Query(ctx, `
		select r.app_id, date_trunc('hour', rm.ts, $2) as hour, sum(rm.requests)
		from route_minute rm
		join routes r on r.id = rm.route_id
		where r.app_id is not null and rm.ts >= $1
		group by r.app_id, hour`, from, location.String())
	if err != nil {
		return nil, fmt.Errorf("read hourly requests: %w", err)
	}
	defer rows.Close()
	byApp := make(map[int64]map[time.Time]int64)
	for rows.Next() {
		var (
			appID int64
			ts    time.Time
			count int64
		)
		if err := rows.Scan(&appID, &ts, &count); err != nil {
			return nil, fmt.Errorf("scan hourly requests: %w", err)
		}
		if byApp[appID] == nil {
			byApp[appID] = make(map[time.Time]int64)
		}
		byApp[appID][ts.UTC()] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read hourly requests: %w", err)
	}
	return byApp, nil
}

// RoutePathStat is the summed path data of one route and pattern.
type RoutePathStat struct {
	Method   string
	Pattern  string
	Requests int64
	S4xx     int64
	S5xx     int64
	Latency  Histogram
}

// RoutePathStats sums the path windows of the given routes over a range, by
// method and pattern: the routes of one app share its paths, so a pattern
// served by two routers is one row.
func (s *Store) RoutePathStats(ctx context.Context, routeIDs []int64, from, to time.Time) ([]RoutePathStat, error) {
	if len(routeIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		select method, pattern, sum(requests), sum(s4xx), sum(s5xx), raedar_hist_sum(latency)
		from path_window
		where route_id = any($1) and ts >= $2 and ts < $3
		group by method, pattern`, routeIDs, from, to)
	if err != nil {
		return nil, fmt.Errorf("read path stats: %w", err)
	}
	defer rows.Close()
	var stats []RoutePathStat
	for rows.Next() {
		var (
			stat      RoutePathStat
			histogram []int32
		)
		if err := rows.Scan(&stat.Method, &stat.Pattern, &stat.Requests, &stat.S4xx,
			&stat.S5xx, &histogram); err != nil {
			return nil, fmt.Errorf("scan path stat: %w", err)
		}
		if stat.Latency, err = LoadHistogram(histogram); err != nil {
			return nil, fmt.Errorf("read path stats: %w", err)
		}
		stats = append(stats, stat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read path stats: %w", err)
	}
	return stats, nil
}
