# Raedar

Monitoring and alerting for a server that runs everything in Docker behind Traefik.

Raedar runs as one container next to your apps. It finds your apps from Docker Compose, your routes and domains from Traefik labels, reads the Traefik access log, and watches containers, the host, systemd jobs and TLS certificates. It tells you when something goes wrong and shows you how your server behaves over time.

## What it does

- **Alerts that say something useful.** Error rate up, responses slower than usual for this hour, a route with no backend, a container crashing or restart-looping, a disk filling up, a failed backup job, a certificate about to expire. One message when a problem starts, one when it ends, with context: the deploy that preceded it, the endpoint behind it.
- **Telegram, SMS and webhooks.** SMS through a generic HTTP shape that handles every provider; critical incidents can go to SMS while everything else goes to Telegram.
- **Silences and quiet hours.** Maintenance windows, mutes, pager cooldowns, auto-deploy silences and quiet hours stop the noise without losing the incident history. Acknowledge, mute or unmute from the Telegram chat.
- **Nothing to configure per app.** New apps, routes and domains appear on their own. Error and latency alerts compare each route with its own normal behavior.
- **One live screen.** The host and every app on one page that keeps itself current, with what needs attention beside them. An app opens in place: requests, errors, latency, CPU and memory on one time axis, deploys and crashes marked on it. Click any moment to see the container logs from then.
- **Patterns.** Week heatmaps, daily profiles and long-term trends show when things tend to happen.
- **Compare.** Several apps on one aligned timeline with exact combined totals; optional active availability checks for idle apps.
- **Read-only and small.** One process, read-only access to Docker through a socket proxy, history in PostgreSQL (bundled in the example stack, or your own).

## Requirements

- Docker with Compose
- Traefik v3 with a JSON access log
- PostgreSQL 14 or newer
- A Docker socket proxy (recommended)

## Documentation

Start with the [overview](docs/overview.md), or see [all documents](docs/README.md). Install with the portable Compose stack in [deploy/](deploy/README.md).

## Status

Raedar is stable and in use; 1.1 is the current release line. The design is described in [docs](docs/README.md), and the [changelog](CHANGELOG.md) lists what changed in each release.

## License

[MIT](LICENSE)
