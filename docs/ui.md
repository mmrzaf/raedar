# User interface

The UI answers "is everything fine?" in seconds and "what happened, and when does it happen?" in a minute. It is read-only apart from silences, works on a phone (alert links are usually opened from one), and follows the system's light or dark mode; a button in the footer switches between system, light and dark and remembers the choice in the browser.

The screen is rendered on the server, and so are the panels it opens. Charts and live logs use a small amount of plain JavaScript (ES modules) and [uPlot](https://github.com/leeoniya/uPlot); there is no front-end build step. Everything the pages load is served by Raedar itself, with no CDN, external font or script, and a `Content-Security-Policy` of `default-src 'self'` enforces it.

Times in tables and on chart axes use 24-hour clocks in `RAEDAR_TZ`, never the browser's zone. Quantities are shown in readable units: latency as `63 ms` or `1.5 s`, CPU in cores, sizes in powers of 1024. A latency above the histogram's upper bound (60 s) is shown as `>60 s`, because only a lower bound is known, and a latency with no requests behind it is shown as `—`. Request and byte counts are zero in a bin without traffic, so their lines drop to the axis while an app is idle. Rates, latency and container or host samples leave a gap where a bin has no data instead of drawing a zero, and a value with no neighbours is drawn as a dot. Tables sort by a click on a column header; the order lasts for the browser session.

## The screen `/`

Raedar has one screen, and it refreshes itself. There are no pages to go between: the host and every app are rows, and a row opens in place into its panel. Next to them, a column holds what needs attention, the events, and the alerting record.

- **Top line.** The host name and one sentence on how it is: "All systems normal", how many incidents are open, which apps need attention, or which data source is not working, with the time of the last refresh. When a refresh fails, the time says "not updating" and the last state stays on screen.
- **Host strip.** CPU and load, memory available, swap, each filesystem (free space, and "full in N days" when growing, "over a year" beyond 365 days), Docker's reclaimable disk, and whether the certificates and systemd units are fine. Meters turn amber from 75 % and red from 90 %.
- **Apps.** One row per app, apps with problems first, then by traffic:

  | Column | Content |
  |---|---|
  | Status | A dot and an edge in the worst of: open incidents, stopped or unhealthy containers. A container that ran to completion (exit code 0, no restart policy), like a migration job, does not count. |
  | App | Name, and its domains underneath. |
  | Requests | Requests per minute over the last hour (one decimal below 10), with a sparkline of the last 24 local hours, the current one included. |
  | 5xx | 5xx rate over the last hour, marked when above its baseline. |
  | p95 | p95 latency over the last hour, marked when well above its baseline. `—` when there was no traffic. |
  | CPU, memory | Sum over the app's containers; memory with its share of the limits when all containers have one. CPU is in cores with two significant digits, such as `0.042 cores`, and `<0.01 cores` below that. |
  | Containers | Running / total, with restarts in the last 24 hours. |
  | Deployed | When Raedar last recorded a deploy or recreate of the app, however long ago; "never" only when none was recorded. |

  On a phone a row shows the name, requests, 5xx, p95 and containers.
- **Alerts column.** First **Needs attention**: the open incidents, most severe first, and the data sources that are degraded or unavailable with their last error; or "Nothing needs attention". Then the latest **Events**. Then, folded: **Resolved incidents** of the last 30 days, **Silences** with the form to add one, and **Deliveries**, every page Raedar produced including the ones it held, cooled down or suppressed. On a narrow screen the column follows the apps, with the attention list on top.

The rows, the top line and the alerts column refresh every 30 seconds without touching an open panel, a sort order, or a form being typed in. When apps come or go, the rows are rebuilt once no panel is open.

### Panels

Clicking the host strip or an app row opens its panel under it; clicking the row again, or Close, folds it. One panel is open at a time. A panel has views, chosen by the tabs at its top, and a time range: presets (1 h, 6 h, 24 h, 7 d, 14 d, 90 d), or drag across any chart to zoom.

Which panel is open, in which view and over which range is the page's URL, such as `/?app=shop&range=24h` or `/?host=1&view=patterns`. A link, a reload and the back button land on the same state. An incident link, `/?incident=812`, opens the incident's app (or the host, for an incident without one) over the hour around it, with the incident at the head of the panel: rule, subject, when it opened, how long it lasted or has been open, whether it was acknowledged, and, folded, its details, the page state per channel and its deliveries. The links in Telegram and webhook messages have this form.

### App: Now

| Chart | Series |
|---|---|
| Requests | Requests per bin, stacked by status class. |
| 5xx rate | 5xx share of the requests in each bin. |
| Latency | p50, p95 and p99. |
| CPU | Per slot. |
| Memory | Per slot. |
| Network | Received and sent bytes per slot. |

The charts share a time axis. The readout at the pointer lists every series, and for a rate or a percentile the requests it rests on: a 5xx rate of `100 %` reads `1 of 1`, latency names the requests once in its header. Deploys and recreates are dashed lines, crashes and warnings coloured lines, incidents shaded spans; the readout names a mark near the pointer.

Clicking a moment on a chart opens a drawer with the logs of the app's containers from 2 minutes before to 2 minutes after it, read live from Docker. A selector picks the container, a text box filters lines, and Follow streams new lines from the start of the window until the drawer is closed. Clicking opens the drawer; dragging zooms. Logs are there as long as Docker keeps them, often hours to days with the common `json-file` settings; Raedar never stores logs.

Below the charts:

- **Availability checks**, when active checks are on: each route's synthetic check, its state, the share of healthy checks in the range and the latest result, or why the route is not checked.
- **Paths** in the range (within path retention, 7 days by default): method, path pattern, requests, 4xx and 5xx counts with their share, p50 and p95, summed across the app's routes; most 5xx first, then busiest. The first 15 rows show, with a button for the rest.
- **Events** of the app in the range, a deploy's container steps folded under it.
- **Containers**: slot, container, image, state, health, uptime, crashes in the range, CPU and memory now.

### App: Compare

The app beside others on one aligned timeline: the apps of its `raedar.group` by default, or else the busiest other apps; checkboxes and group links change the selection. A totals table gives each app's requests, share of the total, 5xx count and rate, share of all 5xx, p95, bytes sent, and average CPU and memory over the range, and a last row for all of them together. Aligned charts show requests, 5xx rate, p95, CPU, memory and bytes sent per app over the shaded combination, then the deploys and incidents of the apps.

How the combination is computed: counts and bytes are summed; the combined 5xx rate is total 5xx over total requests, never an average of percentages; the combined p95 comes from the merged latency histograms; CPU and memory are summed across containers at each sample time and then averaged per bin. The view shows correlations on a shared time axis and makes no claim about cause.

### Patterns

For seeing when things tend to happen. In an app's panel the subject is the app, one of its routes or one of its slots; in the host's, the host or a filesystem. Pick a metric (requests, error rate, p95, CPU, memory, disk used, load) and a period (4 weeks by default, up to 52).

- **Summary.** The highest and lowest weekday hours, and the last 7 days against the weeks before them.
- **Week heatmap.** Rows are weekdays, columns are hours of the day in `RAEDAR_TZ`, the colour is the metric's average for that hour across the period. The ramp spans the values in the period; with 40 cells or more it spans the 5th to the 95th percentile, so one outlying hour does not wash out the rest, and the legend then marks its ends as "≤" and "≥" and names the peak. Hovering a cell shows its value against the week average; the peak cell is marked.
- **Day profile.** The average 24-hour curve of the last 7 days against the period before them.
- **Trend.** One value per day across the period (daily total for counts, daily average for gauges, daily maximum for disk), with a 7-day average under the weekday rhythm.

### Host: Now

Charts of CPU, load average, memory available, swap used and each filesystem's used space; the events of no app in the range (systemd units, certificates, data sources); Docker disk usage (images, reclaimable, build cache, volumes, container layers); every checked certificate with its status, issuer, expiry and last check; and the systemd units that failed at some time, with their state, result and since when.

### Events

Each event has its time, its kind and what happened. A deploy is one event: the containers it stopped, removed and started and the health checks they passed while it ran are its steps, folded under it. A crash, an out-of-memory kill, an unhealthy check or a stop outside a deploy stays an event of its own.

### 1.0 links

The pages of 1.0 redirect to the same state of the screen, keeping their range: `/apps/{app}`, `/host`, `/compare`, `/patterns`, `/incidents/{id}`, and `/events`, `/silences` and `/deliveries` to their part of the alerts column.

## About `/about`

Reached from the footer: Raedar version, uptime, effective configuration with secrets masked, every data source with its position and last error, notification channels, and database size per table.

## JSON API

The screen loads chart data from a small JSON API. It is meant for the UI; it is documented here for transparency and may change between minor versions.

| Endpoint | Returns |
|---|---|
| `GET /api/overview` | The status, host, apps, open incidents and recent events the screen shows. |
| `GET /api/series?series=…&series=…&from=…&to=…&points=…` | Time series, one per `series` parameter (at most 20), as `[timestamp, value]` pairs with `null` for a bin without data; a rate or a percentile adds the number of requests it rests on, `[timestamp, value, requests]`. A series reference is `kind/subject/metric` with every part percent-escaped: `app/shop/p95`, `route/shop%40docker/requests`, `slot/12/cpu` (the subject of a slot is its ID), `host//load1`, `disk/%2F/used`. The kind `apps` combines several apps (comma-separated subject, at most 12): `apps/shop,blog/error_rate` sums requests, errors and bytes, merges latency histograms for percentiles, and adds `cpu`, `memory`, `net_rx`, `net_tx` over all their containers plus `containers` (running count, minute data only). Each answer carries its `unit`, `metric` and a `label`. A malformed reference or a metric the kind does not have is a `400`, an unknown app, route, slot or disk a `404`. |
| `GET /api/baseline?route=…&from=…&to=…` | Baseline values for each hour of the range, which may be as long as hourly retention. |
| `GET /api/paths?app=…&route=…&from=…&to=…` | Path statistics: method, pattern, requests, 4xx and 5xx counts, p50 and p95, summed over the app's routes for each method and pattern, most 5xx first and then busiest. |
| `GET /api/events?app=…&kind=…&from=…&to=…` | Events and incidents. |
| `GET /panel?…` and `GET /live` | HTML fragments of the screen: a panel for the same query as `/`, and the parts that refresh. |
| `GET /api/patterns?series=…&weeks=…` | Heatmap, day profile and trend, with the series unit. Hours and days without data are `null`. |
| `GET /api/logs?container=…&since=…&until=…&follow=…` | Container logs from `since` to `until` as text; `until` defaults to four minutes after `since`. With `follow=true`, every line from `since` on as server-sent events, until the client disconnects (`until` is ignored). A non-following window over 8 MiB returns `413`; responses are `no-store`. `404` for a container that no longer exists, `400` for a bad time or `until` before `since`. |
| `GET /healthz` | `200` when the process is running and the database is reachable. Used by the container healthcheck. |

Apart from the heartbeat receiver and the two silence forms (`POST /silences` and `POST /silences/{id}/delete`, which refuse requests from other origins), every endpoint is `GET`. Raedar has no endpoint that changes anything on the host.
