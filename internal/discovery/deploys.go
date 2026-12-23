package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mmrzaf/raedar/internal/store"
)

// persist writes the model through the store and records the deploys and
// disappearances it implies.
func (d *Discoverer) persist(ctx context.Context, model, previous *Model) error {
	now := d.clock.Now()
	for _, name := range sortedKeys(model.Apps) {
		app := model.Apps[name]
		id, err := d.store.UpsertApp(ctx, app.Name, now)
		if err != nil {
			return err
		}
		app.ID = id
		for _, key := range sortedKeys(app.Slots) {
			slot := app.Slots[key]
			slotID, err := d.store.UpsertSlot(ctx, store.Slot{
				AppID:   id,
				Key:     slot.Key,
				Service: slot.Service,
				Replica: slot.Replica,
			}, now)
			if err != nil {
				return err
			}
			slot.ID = slotID
		}
	}
	// Deploys are detected against what the database remembers of each slot,
	// not against the previous model, which forgets a container once it is
	// removed. Read it before this pass writes the new containers.
	latest, err := d.store.LatestSlotContainers(ctx)
	if err != nil {
		return err
	}
	// The changes come first: once the new containers are stored, a pass that
	// failed in between would no longer find them.
	if err := d.recordChanges(ctx, latest, model, now); err != nil {
		return err
	}
	seen := make(map[string]bool, len(model.Containers))
	for _, id := range sortedKeys(model.Containers) {
		container := model.Containers[id]
		seen[id] = true
		if container.Slot == nil || container.Slot.ID == 0 {
			continue
		}
		if err := d.store.UpsertContainer(ctx, store.Container{
			DockerID:  container.ID,
			SlotID:    container.Slot.ID,
			Name:      container.Name,
			ImageRef:  container.ImageRef,
			ImageID:   container.ImageID,
			CreatedAt: container.CreatedAt,
			StartedAt: container.StartedAt,
		}); err != nil {
			return err
		}
	}
	var gone []string
	for id := range previous.Containers {
		if !seen[id] {
			gone = append(gone, id)
		}
	}
	if err := d.store.MarkContainersRemoved(ctx, gone, now); err != nil {
		return err
	}
	for _, name := range sortedKeys(model.Routes) {
		route := model.Routes[name]
		var appID *int64
		if route.App != nil && route.App.ID > 0 {
			appID = &route.App.ID
		}
		id, err := d.store.UpsertRoute(ctx, store.Route{
			Name:        route.Name,
			AppID:       appID,
			Kind:        route.Kind,
			Rule:        route.Rule,
			Domains:     route.Domains,
			TLS:         route.TLS,
			Passthrough: route.Passthrough,
			Origin:      route.Origin,
		}, now)
		if err != nil {
			return err
		}
		route.ID = id
	}
	archived, err := d.store.ArchiveStaleApps(ctx, now.Add(-appArchiveAfter), now)
	if err != nil {
		return err
	}
	for _, name := range archived {
		d.logger.Info("archived app", slog.String("app", name))
	}
	return nil
}

// recordChanges records the deploy and recreated events a resync implies: a
// new container in a slot whose image differs from the slot's previous
// container is a deploy, the same image is a recreation. latest holds the
// previous container of each slot.
func (d *Discoverer) recordChanges(ctx context.Context, latest map[int64]store.Container, model *Model, now time.Time) error {
	for _, appName := range sortedKeys(model.Apps) {
		app := model.Apps[appName]
		for _, key := range sortedKeys(app.Slots) {
			slot := app.Slots[key]
			container := slot.Container
			if container == nil {
				continue
			}
			previous, ok := latest[slot.ID]
			if !ok || previous.DockerID == container.ID || container.CreatedAt.Before(previous.CreatedAt) {
				continue
			}
			if previous.ImageID == container.ImageID {
				if err := d.recordRecreated(ctx, app, slot, container, now); err != nil {
					return err
				}
				continue
			}
			old := &Container{ID: previous.DockerID, Name: previous.Name, ImageRef: previous.ImageRef, ImageID: previous.ImageID}
			if err := d.recordDeploy(ctx, app, slot, old, container, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// deployChange is one slot's image change in a deploy event.
type deployChange struct {
	// Slot is the slot key and SlotID its ID; the ID is 0 before the slot
	// was stored.
	Slot   string `json:"slot"`
	SlotID int64  `json:"slot_id,omitempty"`
	// Service is the Compose service name.
	Service string `json:"service"`
	// OldImage and NewImage are the image references before and after.
	OldImage string `json:"old_image"`
	NewImage string `json:"new_image"`
	// OldImageID and NewImageID are the short image IDs before and after.
	OldImageID string `json:"old_image_id"`
	NewImageID string `json:"new_image_id"`
}

// deployData is the payload of a deploy event.
type deployData struct {
	// Services are the Compose services involved.
	Services []string `json:"services"`
	// Changes are the individual slot changes.
	Changes []deployChange `json:"changes"`
}

// slotIDs returns the stored slots the deploy changed.
func (data deployData) slotIDs() []int64 {
	ids := make([]int64, 0, len(data.Changes))
	for _, change := range data.Changes {
		if change.SlotID > 0 {
			ids = append(ids, change.SlotID)
		}
	}
	return ids
}

// recordDeploy records a deploy, merging deploys of the same app within
// deployMergeWindow into one event.
func (d *Discoverer) recordDeploy(ctx context.Context, app *App, slot *Slot, old *Container, container *Container, now time.Time) error {
	change := deployChange{
		Slot:       slot.Key,
		SlotID:     slot.ID,
		Service:    slot.Service,
		OldImage:   old.ImageRef,
		NewImage:   container.ImageRef,
		OldImageID: shortImageID(old.ImageID),
		NewImageID: shortImageID(container.ImageID),
	}
	at := container.CreatedAt
	if at.IsZero() {
		at = now
	}
	if app.ID > 0 {
		recent, err := d.store.RecentEvent(ctx, app.ID, store.EventDeploy, at.Add(-deployMergeWindow))
		if err != nil {
			return err
		}
		if recent != nil {
			var merged deployData
			if err := json.Unmarshal(recent.Data, &merged); err != nil {
				return fmt.Errorf("decode deploy event %d: %w", recent.ID, err)
			}
			if slices.Contains(merged.Changes, change) {
				return nil // recorded by a pass that failed after it
			}
			merged.Services = appendUnique(merged.Services, change.Service)
			merged.Changes = append(merged.Changes, change)
			if err := d.updateEvent(ctx, recent.ID, deployTitle(merged), merged); err != nil {
				return err
			}
			return d.store.AttachSteps(ctx, recent.ID, merged.slotIDs(), recent.TS.Add(-stepsBefore), at.Add(stepsAfter))
		}
	}
	appID := app.ID
	slotID := slot.ID
	event := store.Event{
		TS:       at,
		Kind:     store.EventDeploy,
		Severity: store.SeverityInfo,
		Subject:  app.Name,
		Title:    deployTitle(deployData{Services: []string{slot.Service}, Changes: []deployChange{change}}),
	}
	if appID > 0 {
		event.AppID = &appID
	}
	if slotID > 0 {
		event.SlotID = &slotID
	}
	data, err := json.Marshal(deployData{Services: []string{slot.Service}, Changes: []deployChange{change}})
	if err != nil {
		return fmt.Errorf("encode deploy event: %w", err)
	}
	event.Data = data
	id, err := d.store.AddEvent(ctx, event)
	if err != nil {
		return err
	}
	if slotID > 0 {
		if err := d.store.AttachSteps(ctx, id, []int64{slotID}, at.Add(-stepsBefore), at.Add(stepsAfter)); err != nil {
			return err
		}
	}
	d.logger.Info("deploy", slog.String("app", app.Name), slog.String("slot", slot.Key),
		slog.String("image", container.ImageRef))
	d.silenceDeploy(ctx, app.ID, app.Name, container.ImageRef, at)
	return nil
}

// silenceDeploy writes an app-scoped silence for the deploy just
// recorded. It is idempotent per (app, image): re-recording the same
// deploy does not extend or duplicate the silence.
func (d *Discoverer) silenceDeploy(ctx context.Context, appID int64, appName, image string, at time.Time) {
	if d.deploySilence <= 0 || appID <= 0 {
		return
	}
	id := appID
	endsAt := at.Add(d.deploySilence)
	now := d.clock.Now()
	if endsAt.Before(now) {
		endsAt = now.Add(d.deploySilence)
	}
	key := fmt.Sprintf("deploy:%d:%s", appID, image)
	reason := fmt.Sprintf("deploy %s", image)
	if _, err := d.store.CreateSilence(ctx, store.Silence{
		Kind:      store.SilenceAutoDeploy,
		AppID:     &id,
		Reason:    reason,
		StartsAt:  now,
		EndsAt:    endsAt,
		CreatedBy: strPtr("auto:deploy"),
		DedupKey:  &key,
	}); err != nil {
		d.logger.Warn("record auto-deploy silence", slog.String("app", appName), slog.String("error", err.Error()))
	}
}

// strPtr returns a pointer to s.
func strPtr(s string) *string { return &s }

// updateEvent replaces the title and payload of an event.
func (d *Discoverer) updateEvent(ctx context.Context, id int64, title string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode event %d: %w", id, err)
	}
	return d.store.UpdateEvent(ctx, id, title, data)
}

// deployTitle returns the title of a deploy event. A rebuilt image under an
// unchanged reference is told apart by its image IDs.
func deployTitle(data deployData) string {
	if len(data.Changes) == 1 {
		change := data.Changes[0]
		if change.OldImage == change.NewImage {
			return fmt.Sprintf("deploy: %s rebuilt (%s → %s)", change.NewImage, change.OldImageID, change.NewImageID)
		}
		return fmt.Sprintf("deploy: %s → %s", change.OldImage, change.NewImage)
	}
	return fmt.Sprintf("deploy: %d slots (%s)", len(data.Changes), strings.Join(data.Services, ", "))
}

// recordRecreated records that a slot's container was recreated from the same
// image.
func (d *Discoverer) recordRecreated(ctx context.Context, app *App, slot *Slot, container *Container, now time.Time) error {
	at := container.CreatedAt
	if at.IsZero() {
		at = now
	}
	payload := struct {
		Image   string `json:"image"`
		ImageID string `json:"image_id"`
	}{Image: container.ImageRef, ImageID: shortImageID(container.ImageID)}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode recreated event: %w", err)
	}
	if app.ID > 0 && slot.ID > 0 {
		// The event has the container's creation time, so one that exists was
		// recorded by a pass that failed after it.
		recorded, err := d.store.HasSlotEvent(ctx, slot.ID, store.EventRecreated, at)
		if err != nil {
			return err
		}
		if recorded {
			return nil
		}
	}
	event := store.Event{
		TS:       at,
		Kind:     store.EventRecreated,
		Severity: store.SeverityInfo,
		Subject:  app.Name,
		Title:    "recreated: " + container.ImageRef,
		Data:     data,
	}
	if app.ID > 0 {
		event.AppID = &app.ID
	}
	if slot.ID > 0 {
		event.SlotID = &slot.ID
	}
	id, err := d.store.AddEvent(ctx, event)
	if err != nil {
		return err
	}
	if slot.ID > 0 {
		if err := d.store.AttachSteps(ctx, id, []int64{slot.ID}, at.Add(-stepsBefore), at.Add(stepsAfter)); err != nil {
			return err
		}
	}
	d.logger.Info("recreated", slog.String("app", app.Name), slog.String("slot", slot.Key))
	return nil
}

// shortImageID returns the twelve characters Docker shows for an image ID.
func shortImageID(imageID string) string {
	id := imageID
	for _, prefix := range []string{"sha256:", "sha512:"} {
		if trimmed, ok := strings.CutPrefix(id, prefix); ok {
			id = trimmed
		}
	}
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// appendUnique appends value unless it is already in values.
func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}
