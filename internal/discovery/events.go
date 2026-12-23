package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/mmrzaf/raedar/internal/backoff"
	"github.com/mmrzaf/raedar/internal/docker"
	"github.com/mmrzaf/raedar/internal/store"
)

// watchEvents follows the Docker event stream and passes every event to the
// loop, reconnecting after a stream ends. The first stream begins with the
// events since the given time, and a new one continues after the last event, so a crash is seen although the stream was down, as when a socket
// proxy closes idle connections.
func (d *Discoverer) watchEvents(ctx context.Context, client *docker.Client, since time.Time, events chan<- docker.Event) {
	retries := backoff.New(retryBase, retryMax)
	for ctx.Err() == nil {
		started := d.clock.Now()
		err := client.Events(ctx, since, func(event docker.Event) {
			since = event.Time.Add(1)
			select {
			case events <- event:
			case <-ctx.Done():
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.logger.Warn("Docker event stream ended", slog.String("error", err.Error()))
		}
		if d.clock.Now().Sub(started) > retryMax {
			retries.Reset() // the stream worked for a while before it ended
		}
		select {
		case <-ctx.Done():
			return
		case <-d.clock.After(retries.Next()):
		}
	}
}

// handleEvent turns one Docker event into lifecycle events and asks for a
// resync when the set of containers may have changed.
func (d *Discoverer) handleEvent(ctx context.Context, event docker.Event, resync chan<- struct{}) {
	for _, lifecycle := range d.classifier.Feed(event) {
		d.recordLifecycle(ctx, lifecycle)
	}
	switch event.Action {
	case "create", "start", "die", "destroy", "rename", "restart":
		select {
		case resync <- struct{}{}:
		default:
		}
	}
}

// flushPending records the die events whose grace period passed.
func (d *Discoverer) flushPending(ctx context.Context) {
	for _, lifecycle := range d.classifier.Flush(d.clock.Now()) {
		d.recordLifecycle(ctx, lifecycle)
	}
}

// lifecycleTarget returns the app and slot a lifecycle event belongs to. It
// finds the container in the model by ID and otherwise places it by its
// labels, so a container that appeared after the last resync is still
// attributed to its slot. ok is false for containers the model does not track:
// ignored and one-off containers, and short-lived containers of tools that
// were never part of an app.
func (d *Discoverer) lifecycleTarget(lifecycle LifecycleEvent) (*App, *Slot, bool) {
	model := d.Model()
	if container, ok := model.Containers[lifecycle.ContainerID]; ok {
		return container.App, container.Slot, container.Slot != nil
	}
	id := identify(lifecycle.Name, lifecycle.Labels, "")
	if !id.Tracked() {
		return nil, nil, false
	}
	app := model.Apps[id.App]
	if app == nil {
		return nil, nil, false
	}
	slot := app.Slots[id.SlotKey]
	return app, slot, slot != nil
}

// recordLifecycle stores one derived lifecycle event for the app and slot of
// its container. Events of containers outside the model are dropped.
func (d *Discoverer) recordLifecycle(ctx context.Context, lifecycle LifecycleEvent) {
	app, slot, ok := d.lifecycleTarget(lifecycle)
	if !ok {
		return
	}
	event := store.Event{
		TS:       lifecycle.Time,
		Kind:     lifecycle.Kind,
		Severity: store.SeverityInfo,
		Subject:  slot.Key,
		Title:    lifecycleTitle(lifecycle),
	}
	if app.ID > 0 {
		event.AppID = &app.ID
	}
	if slot.ID > 0 {
		event.SlotID = &slot.ID
	}
	payload := struct {
		Image    string `json:"image"`
		ExitCode *int   `json:"exit_code,omitempty"`
		OOM      *bool  `json:"oom,omitempty"`
		Health   string `json:"health,omitempty"`
	}{Image: lifecycle.ImageRef}
	switch lifecycle.Kind {
	case store.EventCrashed:
		exitCode := lifecycle.ExitCode
		oom := lifecycle.OOMKilled
		payload.ExitCode = &exitCode
		payload.OOM = &oom
		event.Severity = store.SeverityWarning
	case store.EventHealth:
		payload.Health = lifecycle.Health
	}
	data, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("encode container event", slog.String("error", err.Error()))
		return
	}
	event.Data = data
	if app.ID > 0 && slot.ID > 0 && isStep(lifecycle) {
		parent, err := d.store.DeployAround(ctx, app.ID, slot.ID, lifecycle.Time, lifecycle.Time.Add(-stepsAfter), lifecycle.Time.Add(stepsBefore))
		if err != nil {
			d.logger.Warn("find the deploy of a container event", slog.String("error", err.Error()))
		}
		event.ParentID = parent
	}
	if _, err := d.store.AddEvent(ctx, event); err != nil {
		d.logger.Warn("record container event", slog.String("kind", string(lifecycle.Kind)), slog.String("error", err.Error()))
	}
}

// isStep reports whether a lifecycle event is an expected part of a deploy:
// containers stopping, being removed, starting and reporting health, but not
// crashing or turning unhealthy.
func isStep(lifecycle LifecycleEvent) bool {
	switch lifecycle.Kind {
	case store.EventStopped, store.EventRemoved, store.EventStarted:
		return true
	case store.EventHealth:
		return lifecycle.Health != "unhealthy"
	}
	return false
}

// exitSignals names the exit codes of a process ended by a signal, 128 plus
// the signal number, for the signals that end containers in practice.
var exitSignals = map[int]string{
	128 + 1:  "SIGHUP",
	128 + 2:  "SIGINT",
	128 + 6:  "SIGABRT",
	128 + 9:  "SIGKILL",
	128 + 11: "SIGSEGV",
	128 + 15: "SIGTERM",
}

// lifecycleTitle returns the one-line title of a lifecycle event.
func lifecycleTitle(lifecycle LifecycleEvent) string {
	switch lifecycle.Kind {
	case store.EventCrashed:
		code := fmt.Sprintf("exit code %d", lifecycle.ExitCode)
		if signal, ok := exitSignals[lifecycle.ExitCode]; ok {
			code += " (" + signal + ")"
		}
		if lifecycle.OOMKilled {
			return "crashed: " + code + ", out of memory"
		}
		return "crashed: " + code
	case store.EventHealth:
		return "health: " + lifecycle.Health
	default:
		return string(lifecycle.Kind)
	}
}
