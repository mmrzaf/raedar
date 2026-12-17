package discovery

import (
	"strconv"
	"strings"
)

// identity is where a container belongs, as far as its name and labels say.
// The model builder reads it from an inspect response and the event handler
// from the attributes of a Docker event, so both place a container the same
// way.
type identity struct {
	// App is the raedar.app label, the Compose project, or the container name.
	App string
	// SlotKey is "service #number" for Compose containers, otherwise the
	// container name.
	SlotKey string
	// Service is the Compose service name, or the container name.
	Service string
	// Replica is the Compose container number, 1 for standalone containers.
	Replica int
	// Ignored reports whether the container carries raedar.ignore=true.
	Ignored bool
	// OneOff reports whether the container was started by docker compose run.
	OneOff bool
	// Standalone reports whether the container belongs to no Compose project
	// and carries no raedar.app label.
	Standalone bool
	// Restarts reports whether Docker keeps the container running: its
	// restart policy is always or unless-stopped.
	Restarts bool
}

// identify reads the identity of a container from its name, labels and
// restart policy. The policy is empty when it is unknown, as in a Docker event.
func identify(name string, labels map[string]string, restartPolicy string) identity {
	id := identity{
		App:      name,
		SlotKey:  name,
		Service:  name,
		Replica:  1,
		Ignored:  isTrue(labels[labelIgnore]),
		OneOff:   isTrue(labels[labelComposeOneOff]),
		Restarts: restartPolicy == "always" || restartPolicy == "unless-stopped",
	}
	if app := strings.TrimSpace(labels[labelApp]); app != "" {
		id.App = app
	} else if project := strings.TrimSpace(labels[labelComposeProject]); project != "" {
		id.App = project
	} else {
		id.Standalone = true
	}
	service := strings.TrimSpace(labels[labelComposeService])
	number := strings.TrimSpace(labels[labelComposeNumber])
	if service != "" {
		id.Service = service
		if n, err := strconv.Atoi(number); err == nil && n > 0 {
			id.Replica = n
		}
		if number != "" {
			id.SlotKey = service + " #" + number
		}
	}
	return id
}

// Tracked reports whether the container belongs in the model: a Compose
// service, a container labelled raedar.app, or a standalone container that
// Docker keeps running. Ignored containers, one-off containers such as
// migrations or shells, and standalone containers that run once, such as
// build or job containers, are not monitored: they get no app, no samples,
// no events and no alerts.
func (i identity) Tracked() bool {
	return !i.Ignored && !i.OneOff && (!i.Standalone || i.Restarts)
}
