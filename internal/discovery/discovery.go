package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mmrzaf/raedar/internal/backoff"
	"github.com/mmrzaf/raedar/internal/clock"
	"github.com/mmrzaf/raedar/internal/docker"
	"github.com/mmrzaf/raedar/internal/sourcestatus"
	"github.com/mmrzaf/raedar/internal/store"
)

// SourceName names the Docker API in the source state.
const SourceName = "docker"

const (
	// resyncInterval is how often the whole model is rebuilt.
	resyncInterval = 5 * time.Minute
	// retryBase and retryMax bound the delay between attempts to reach the
	// Docker API and between reconnects of its event stream.
	retryBase = time.Second
	retryMax  = 30 * time.Second
	// resyncDebounce coalesces a burst of container events into one resync.
	resyncDebounce = 300 * time.Millisecond
	// pendingFlushInterval is how often outstanding crash classifications are
	// completed.
	pendingFlushInterval = time.Second
	// deployMergeWindow is how long deploys of one app are merged into a
	// single event.
	deployMergeWindow = 2 * time.Minute
	// stepsBefore and stepsAfter bound the container lifecycle events around
	// a deploy that count as its steps: the old container stops shortly
	// before the new one is created, and the new one reports healthy after
	// its start period.
	stepsBefore = 2 * time.Minute
	stepsAfter  = 5 * time.Minute
	// appArchiveAfter is how long an app without containers stays active.
	appArchiveAfter = 7 * 24 * time.Hour
	// eventBuffer is how many daemon events wait to be processed.
	eventBuffer = 1024
)

// Discoverer keeps the model of apps, slots, containers and routes up to date
// from the Docker API and records deploys and container lifecycle events.
type Discoverer struct {
	host        string
	traefikName string
	self        string
	store       *store.Store
	logger      *slog.Logger
	status      *sourcestatus.Reporter
	clock       clock.Clock
	resyncEvery time.Duration

	mu           sync.Mutex
	connected    *docker.Client
	model        *Model
	accessRoutes map[string]*Route

	// inspected holds the last answer for each listed container, for a
	// resync in which the daemon fails to describe one. Only Resync uses it.
	inspected map[string]docker.ContainerInspect

	classifier *classifier

	// deploySilence, when > 0, creates an app-scoped silence after every
	// deploy so a restart does not page. Set through SetDeploySilence.
	deploySilence time.Duration
}

// SetDeploySilence configures the auto-deploy silence window. Zero
// disables it.
func (d *Discoverer) SetDeploySilence(window time.Duration) {
	d.deploySilence = window
}

// New returns a discoverer for the Docker API at host, which is a unix:// or
// tcp:// address. traefikName is the configured Traefik container name, empty
// for detection. self is the process host name, used to find Raedar's own
// container among the containers the daemon reports.
func New(host, traefikName, self string, st *store.Store, logger *slog.Logger, clock clock.Clock) *Discoverer {
	return &Discoverer{
		host:        host,
		traefikName: traefikName,
		self:        self,
		store:       st,
		logger:      logger,
		clock:       clock,
		resyncEvery: resyncInterval,
		classifier:  newClassifier(),
		model: &Model{
			Apps:       make(map[string]*App),
			Routes:     make(map[string]*Route),
			Containers: make(map[string]*Container),
		},
		accessRoutes: make(map[string]*Route),
		status:       sourcestatus.New(SourceName, st, clock, logger),
	}
}

// Run keeps the model up to date until ctx is done: it connects to the Docker
// API, retrying while it is unreachable, runs a full discovery pass, and then
// follows the Docker event stream with a full resync every resyncEvery and one
// after container events. Load must have been called first, so that routes and
// apps are known from the first request.
func (d *Discoverer) Run(ctx context.Context) error {
	retries := backoff.New(retryBase, retryMax)
	for ctx.Err() == nil {
		client, err := d.client(ctx)
		if err != nil {
			d.status.Report(ctx, store.StatusUnavailable, err)
			d.logger.Warn("Docker API not reachable", slog.String("error", err.Error()))
			select {
			case <-ctx.Done():
				return nil
			case <-d.clock.After(retries.Next()):
			}
			continue
		}
		retries.Reset()
		d.run(ctx, client)
	}
	return nil
}

// client returns the connected Docker client, connecting when needed.
func (d *Discoverer) client(ctx context.Context) (*docker.Client, error) {
	d.mu.Lock()
	client := d.connected
	d.mu.Unlock()
	if client != nil {
		return client, nil
	}
	client, err := docker.Connect(ctx, d.host)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.connected = client
	d.mu.Unlock()
	return client, nil
}

// run follows the Docker event stream and resyncs until ctx is done.
func (d *Discoverer) run(ctx context.Context, client *docker.Client) {
	since := d.clock.Now()
	if err := d.Resync(ctx); err != nil {
		d.logger.Warn("initial Docker discovery failed", slog.String("error", err.Error()))
	}
	events := make(chan docker.Event, eventBuffer)
	go d.watchEvents(ctx, client, since, events)
	resync := make(chan struct{}, 1)
	ticker := time.NewTicker(d.resyncEvery)
	defer ticker.Stop()
	flush := time.NewTicker(pendingFlushInterval)
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-events:
			d.handleEvent(ctx, event, resync)
		case <-resync:
			d.coalesce(ctx, resync)
			d.resyncAndLog(ctx)
		case <-flush.C:
			d.flushPending(ctx)
		case <-ticker.C:
			d.resyncAndLog(ctx)
		}
	}
}

// coalesce waits until a burst of resync requests has quieted down.
func (d *Discoverer) coalesce(ctx context.Context, resync <-chan struct{}) {
	for {
		select {
		case <-resync:
		case <-d.clock.After(resyncDebounce):
			return
		case <-ctx.Done():
			return
		}
	}
}

// resyncAndLog rebuilds the model, logging a failure without stopping.
func (d *Discoverer) resyncAndLog(ctx context.Context) {
	if err := d.Resync(ctx); err != nil {
		d.logger.Warn("Docker discovery failed", slog.String("error", err.Error()))
	}
}

// Load reads the persisted model into memory, so that a resync recognizes
// deploys that happened while Raedar was down.
func (d *Discoverer) Load(ctx context.Context) error {
	persisted, err := d.store.LoadModel(ctx)
	if err != nil {
		return err
	}
	model := &Model{
		Apps:       make(map[string]*App),
		Routes:     make(map[string]*Route),
		Containers: make(map[string]*Container),
	}
	appsByID := make(map[int64]*App, len(persisted.Apps))
	for _, app := range persisted.Apps {
		loaded := &App{
			ID:     app.ID,
			Name:   app.Name,
			Alerts: true,
			Slots:  make(map[string]*Slot),
			Routes: make(map[string]*Route),
		}
		model.Apps[app.Name] = loaded
		appsByID[app.ID] = loaded
	}
	slotsByID := make(map[int64]*Slot, len(persisted.Slots))
	for _, slot := range persisted.Slots {
		app := appsByID[slot.AppID]
		if app == nil {
			continue
		}
		loaded := &Slot{ID: slot.ID, App: app, Key: slot.Key, Service: slot.Service, Replica: slot.Replica}
		app.Slots[slot.Key] = loaded
		slotsByID[slot.ID] = loaded
	}
	for _, container := range persisted.Containers {
		slot := slotsByID[container.SlotID]
		if slot == nil {
			continue
		}
		loaded := &Container{
			ID:        container.DockerID,
			Name:      container.Name,
			ImageRef:  container.ImageRef,
			ImageID:   container.ImageID,
			CreatedAt: container.CreatedAt,
			Slot:      slot,
			App:       slot.App,
		}
		model.Containers[loaded.ID] = loaded
		if slot.Container == nil || slot.Container.CreatedAt.Before(loaded.CreatedAt) {
			slot.Container = loaded
		}
	}
	for _, route := range persisted.Routes {
		loaded := &Route{
			ID:          route.ID,
			Name:        route.Name,
			Kind:        route.Kind,
			Rule:        route.Rule,
			Domains:     route.Domains,
			TLS:         route.TLS,
			Passthrough: route.Passthrough,
			Origin:      route.Origin,
		}
		if route.AppID != nil {
			loaded.App = appsByID[*route.AppID]
		}
		if loaded.App != nil {
			loaded.App.Routes[route.Name] = loaded
		}
		model.Routes[route.Name] = loaded
	}
	d.publish(model)
	return nil
}

// Model returns the current model. It is never nil: before the first load it is
// empty. The caller must not modify it.
func (d *Discoverer) Model() *Model {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.model
}

// Healthy reports whether the Docker source last worked.
func (d *Discoverer) Healthy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status.Status() == store.StatusOK
}

// TraefikContainer returns the detected Traefik container, nil when there is
// none.
func (d *Discoverer) TraefikContainer() *Container {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.model.Traefik == nil {
		return nil
	}
	return d.model.Traefik.Container
}

// Resync rebuilds the model from the Docker API and persists it.
func (d *Discoverer) Resync(ctx context.Context) error {
	client, err := d.client(ctx)
	if err != nil {
		d.status.Report(ctx, store.StatusUnavailable, err)
		return fmt.Errorf("connect to the Docker API: %w", err)
	}
	listed, err := client.Containers(ctx)
	if err != nil {
		d.status.Report(ctx, store.StatusUnavailable, err)
		return fmt.Errorf("list containers: %w", err)
	}
	inspected := make([]docker.ContainerInspect, 0, len(listed))
	failures := 0
	for _, container := range listed {
		inspect, err := client.Inspect(ctx, container.ID)
		if docker.IsNotFound(err) {
			continue // removed since it was listed
		}
		if err != nil {
			failures++
			d.logger.Warn("inspect container",
				slog.String("container", container.Name), slog.String("error", err.Error()))
			// A container that is only missing from this answer has not gone
			// away: keep what the last one said.
			known, ok := d.inspected[container.ID]
			if !ok {
				continue
			}
			inspect = known
		}
		inspected = append(inspected, inspect)
	}
	d.inspected = make(map[string]docker.ContainerInspect, len(inspected))
	for _, inspect := range inspected {
		d.inspected[inspect.ID] = inspect
	}
	previous := d.Model()
	model := build(inspected, d.traefikName, d.self, d.logger)
	d.mu.Lock()
	seen := slices.Collect(maps.Values(d.accessRoutes))
	d.mu.Unlock()
	for _, route := range previous.Routes {
		if route.Origin == "accesslog" {
			seen = append(seen, route)
		}
	}
	model.addAccessRoutes(seen)
	if err := d.persist(ctx, model, previous); err != nil {
		d.status.Report(ctx, store.StatusUnavailable, err)
		return err
	}
	d.publish(model)
	if failures > 0 {
		d.status.Report(ctx, store.StatusDegraded,
			fmt.Errorf("%d of %d containers could not be inspected", failures, len(listed)))
		return nil
	}
	d.status.Report(ctx, store.StatusOK, nil)
	return nil
}

// publish makes the model current.
func (d *Discoverer) publish(model *Model) {
	d.mu.Lock()
	d.model = model
	d.mu.Unlock()
}
