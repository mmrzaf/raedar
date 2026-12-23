package web

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/mmrzaf/raedar/internal/discovery"
	"github.com/mmrzaf/raedar/internal/store"
)

// baselineAPI returns the baseline of a route for the range's hours.
func (s *Server) baselineAPI(w http.ResponseWriter, request *http.Request) {
	routeName := request.URL.Query().Get("route")
	if routeName == "" {
		badRequest(w, "route is required")
		return
	}
	model := s.model.Model()
	route, ok := model.Routes[routeName]
	if !ok {
		http.NotFound(w, request)
		return
	}
	timeRange, err := seriesRange(request.URL.Query())
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if timeRange.To.Sub(timeRange.From) > s.cfg.Retention.Hour {
		badRequest(w, "the range is longer than the hourly data is kept")
		return
	}
	baselines, err := s.store.Baselines(request.Context())
	if err != nil {
		http.Error(w, "cannot read the baselines", http.StatusInternalServerError)
		return
	}
	byHour := make(map[int]store.Baseline)
	for _, baseline := range baselines {
		if baseline.RouteID == route.ID {
			byHour[baseline.HourOfDay] = baseline
		}
	}
	type entry struct {
		Hour      int      `json:"hour"`
		ErrorRate *float64 `json:"error_rate"`
		P95MS     *float64 `json:"p95_ms"`
		DaysUsed  int      `json:"days_used"`
	}
	entries := []entry{}
	start := timeRange.From.In(s.cfg.Location).Truncate(time.Hour)
	for at := start; at.Before(timeRange.To); at = at.Add(time.Hour) {
		hour := at.In(s.cfg.Location).Hour()
		baseline := byHour[hour]
		entries = append(entries, entry{Hour: hour, ErrorRate: baseline.ErrorRate, P95MS: baseline.P95MS, DaysUsed: baseline.DaysUsed})
	}
	writeJSON(w, map[string]any{"route": routeName, "baselines": entries})
}

// pathsAPI returns the path statistics of an app or a route.
func (s *Server) pathsAPI(w http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	timeRange, err := seriesRange(query)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if query.Get("app") == "" && query.Get("route") == "" {
		badRequest(w, "app or route is required")
		return
	}
	model := s.model.Model()
	var routes []*discovery.Route
	if routeName := query.Get("route"); routeName != "" {
		route, ok := model.Routes[routeName]
		if !ok {
			http.NotFound(w, request)
			return
		}
		routes = []*discovery.Route{route}
	} else {
		app, ok := model.Apps[query.Get("app")]
		if !ok {
			http.NotFound(w, request)
			return
		}
		routes = appRoutes(app)
	}
	paths, err := s.paths(request.Context(), routes, timeRange.From, timeRange.To)
	if err != nil {
		http.Error(w, "cannot read the paths", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"paths": paths})
}

// pathView is one row of the paths table and of the paths API.
type pathView struct {
	Method   string  `json:"method"`
	Pattern  string  `json:"pattern"`
	Requests int64   `json:"requests"`
	S4xx     int64   `json:"s4xx"`
	S5xx     int64   `json:"s5xx"`
	P50      latency `json:"p50"`
	P95      latency `json:"p95"`
}

// paths returns the path statistics of routes between from and to: the
// patterns with server errors first, most errors first, then the busiest.
func (s *Server) paths(ctx context.Context, routes []*discovery.Route, from, to time.Time) ([]pathView, error) {
	routeIDs := make([]int64, 0, len(routes))
	for _, route := range routes {
		routeIDs = append(routeIDs, route.ID)
	}
	stats, err := s.store.RoutePathStats(ctx, routeIDs, from, to)
	if err != nil {
		return nil, err
	}
	views := make([]pathView, 0, len(stats))
	for _, stat := range stats {
		views = append(views, pathView{Method: stat.Method, Pattern: stat.Pattern, Requests: stat.Requests,
			S4xx: stat.S4xx, S5xx: stat.S5xx, P50: percentileOf(&stat.Latency, 50), P95: percentileOf(&stat.Latency, 95)})
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].S5xx != views[j].S5xx {
			return views[i].S5xx > views[j].S5xx
		}
		if views[i].Requests != views[j].Requests {
			return views[i].Requests > views[j].Requests
		}
		if views[i].Pattern != views[j].Pattern {
			return views[i].Pattern < views[j].Pattern
		}
		return views[i].Method < views[j].Method
	})
	return views, nil
}

// appRoutes returns the routes of an app in name order.
func appRoutes(app *discovery.App) []*discovery.Route {
	routes := make([]*discovery.Route, 0, len(app.Routes))
	for _, name := range sortedKeys(app.Routes) {
		routes = append(routes, app.Routes[name])
	}
	return routes
}
