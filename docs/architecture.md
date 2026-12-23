# Architecture

Raedar is one Go binary running in one container. All components live in the same process and share one PostgreSQL connection pool.

```mermaid
flowchart LR
  subgraph Sources
    AL[Traefik access log]
    DK[Docker API<br/>via socket proxy]
    HS[Host<br/>/proc, statfs]
    SD[systemd<br/>over D-Bus]
    TL[Traefik :443<br/>TLS handshakes]
    HB[Heartbeats<br/>from peers]
  end

  AL --> ING[Access log ingester] --> AGG[Aggregator]
  DK --> DIS[Discovery]
  DK --> CS[Container collector]
  HS --> HC[Host collector]
  SD --> SC[systemd collector]
  TL --> TC[TLS checker]
  TL --> PC[Active checks<br/>optional]
  PC --> DB
  DIS --> AGG

  AGG --> DB[(PostgreSQL)]
  CS --> DB
  HC --> DB
  SC --> DB
  TC --> DB
  DIS --> DB
  HB --> RX[Heartbeat receiver] --> DB

  DB --> RU[Rules engine] --> IN[Incidents] --> NO[Notifier]
  NO --> TG[Telegram]
  NO --> SMS[SMS]
  NO --> WH[Webhook]
  DB --> DG[Digest] --> NO
  DB --> WEB[Web UI and JSON API]
  DK -. live logs .-> WEB
```

## Components

| Component | Responsibility |
|---|---|
| Discovery | Builds the model of apps, slots, containers, routes and domains from the Docker API. Records deploys and container lifecycle events. See [discovery.md](discovery.md). |
| Access log ingester | Follows the Traefik JSON access log, from a file or from the Traefik container's output, and turns each line into a measurement for a route and a normalized path. |
| Aggregator | Keeps open per-minute buckets in memory and writes them to PostgreSQL as additive upserts. |
| Container collector | Samples CPU, memory and network for every running container. |
| Host collector | Samples CPU, load, memory, swap and filesystem usage of the host, plus Docker's own disk usage. |
| systemd collector | Reads unit state from systemd over D-Bus. |
| Active checks | Optional. Sends one HTTP request per eligible route to Traefik and records healthy, unhealthy or unreachable, kept apart from access-log traffic. See [data-sources.md](data-sources.md#active-checks). |
| TLS checker | Performs a TLS handshake with Traefik for every routed domain and records what certificate is served. |
| Heartbeat receiver | Accepts heartbeats from other Raedar instances listed as peers. |
| Rules engine | Evaluates the rules in [alerts.md](alerts.md) once a minute, opens and resolves incidents. |
| Notifier | Delivers incident and digest messages to Telegram, SMS and webhooks, with grouping, retries and rate limits. See [notifications.md](notifications.md). |
| Digest | Composes the daily summary. |
| Heartbeat sender | Pings an external URL once a minute while Raedar is healthy. |
| Web | Server-rendered pages, a small JSON API for charts, and live container logs. See [ui.md](ui.md). |
| Store | Schema migrations, writes, hourly rollups, baselines and retention. See [storage.md](storage.md). |

## Schedule

| Task | Cadence |
|---|---|
| Docker event stream | continuous |
| Discovery full resync | every 5 minutes, and immediately on container events |
| Access log ingestion | continuous; buckets flushed every minute |
| Container stats | every 60 seconds |
| Host stats | every 60 seconds |
| Docker disk usage | every 15 minutes |
| systemd units | every 60 seconds |
| TLS checks | every 6 hours per domain (with jitter), and right after a new domain appears |
| Rule evaluation | every 60 seconds, 15 seconds after the minute boundary; it also reads the aggregator's buckets that are not written yet |
| Hourly rollup | every local hour at :05, recomputing the last 3 complete local hours and every queued hour: hours the access log wrote late, and at startup the hours since the newest hourly row; queued hours are rolled up within 5 minutes |
| Baselines | after each hourly rollup |
| Retention cleanup | once a day |
| Digest | once a day at `RAEDAR_DIGEST_AT` |
| Heartbeat sender | every `RAEDAR_HEARTBEAT_INTERVAL` (60 seconds by default) |

## The minute pipeline

1. The ingester reads access log lines as Traefik writes them.
2. Each line is added to an in-memory bucket for its route and minute, and to a bucket for its route, 10-minute window, method and normalized path.
3. Fifteen seconds after each minute boundary, the aggregator writes the content accumulated since the previous flush with additive upserts (`requests = requests + new`, histograms added bucket by bucket). The reader position (file offset or last log timestamp) is saved in the same transaction, so a restart neither loses nor double-counts lines.
4. Every line counts in its own minute, however late it is read: after downtime, the backlog lands minute by minute where it happened, not as one spike. A line older than minute retention is dropped and counted in a gap event. Buckets stay in memory for 5 minutes after their minute ends, so lines Traefik writes slightly out of order join them before they are written for good.
5. While a backlog is read, the aggregator writes whenever 20,000 buckets have unwritten content instead of waiting for the next minute, so memory and transactions stay bounded. A minute older than the rollup's window is queued in `rollup_pending` in the same transaction, and the next rollup recomputes its local hour.
6. The rules engine reads the last complete minutes from the database and from the aggregator's current state.

Container, host and systemd samples are written directly by their collectors once per interval.

## Time

All timestamps are stored in UTC. `RAEDAR_TZ` sets the time zone used for hour-of-day baselines, heatmaps, the digest and display, because traffic patterns follow people's local time. Hourly rollups, baselines, heatmaps and day profiles use local hour boundaries, so zones with half-hour offsets such as `Asia/Tehran` are exact.

## Startup and shutdown

On start, Raedar:

1. Loads and validates configuration. Invalid configuration stops the process with a clear message.
2. Connects to PostgreSQL, retrying until it is reachable.
3. Applies pending migrations under an advisory lock.
4. Loads the persisted apps, slots and routes, so that the access log can attribute its first lines even before Docker answers.
5. Starts the web server and every source. The first discovery pass runs at once in the background; the sources do not wait for it, and each keeps working when another is unavailable.
6. Starts rule evaluation after the first complete minute. Incidents that were open before the restart stay open, and resolve normally if their condition is no longer true.

On SIGTERM it stops the sources, flushes open buckets with their positions (waiting up to 10 seconds) and exits. Pages wait in the database, so one that was not delivered yet is sent after the restart.

## Degraded operation

Only PostgreSQL is required. Every other source can be missing or failing, and Raedar keeps working with the rest.

| Source unavailable | Effect |
|---|---|
| Docker API | No apps, containers, deploys or container metrics. Access log metrics are still recorded under router names. |
| Access log | No request, error or latency data. Container and host monitoring continues. |
| Host mounts | No disk data. CPU, load and memory still come from the container's `/proc`, which reports host-wide values. |
| D-Bus socket | No systemd units. |
| Traefik TLS address | No certificate checks. |
| Docker `SYSTEM` permission | No Docker disk usage breakdown. |

The state of each source (ok, degraded, unavailable, last error) is shown in the UI. A source that fails for 5 minutes opens a `raedar.source` incident, and so does a notification channel that cannot be reached.

If PostgreSQL becomes unreachable while running, the aggregator keeps its buckets in memory and retries the write. When 20,000 buckets are waiting, the access log stops reading until the database returns; the lines stay in the file, which Raedar keeps open across rotation, and are read then.

## Resource budget

| Resource | Target |
|---|---|
| Memory | under 64 MB resident on a host with ~20 containers and ~20 routes; `GOMEMLIMIT` is set below the container limit |
| CPU | well under 5 % of one core at a few hundred requests per second |
| Database connections | at most 4 |
| Database size | typically 100–300 MB with default retention (see [storage.md](storage.md)) |

Memory stays bounded because path patterns are capped per route, open buckets are limited in time, and logs are streamed, never buffered whole.
