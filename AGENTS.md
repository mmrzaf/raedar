# Raedar

Read-only monitoring for one Docker + Traefik host. It runs in production, so judge a change by what its operator will see at 3 a.m.

## Read first

- [docs/overview.md](docs/overview.md): what Raedar is for, and what it leaves out on purpose.
- [docs/decisions.md](docs/decisions.md): before proposing a different design, dependency or feature.
- [docs/development.md](docs/development.md): code layout, running it locally, tests.
- The doc of the area you touch. Rules are in `alerts.md`, delivery policy in `notifications.md`, tables in `storage.md`, labels and deploys in `discovery.md`, the screen in `ui.md`.

The docs are the specification: a difference between them and the code is a bug in one of the two. Find out which, and fix it in the same change.

## Checks

While working, run `go vet ./...` and the tests of the package you changed. The full gate, once at the end:

```sh
gofmt -l .
go vet ./... && go vet -tags integration ./...
staticcheck ./... && staticcheck -tags integration ./...
go test -race ./...
RAEDAR_TEST_DATABASE_URL=postgres://… go test -race -tags integration ./...
```

Integration tests need a throwaway PostgreSQL (CI uses 17); each test creates its own schema. A plain `go test` skips them, and most of the store, rules and discovery is only covered there.

## Settled

- **Unknown is not zero.** What was not measured is null in the database, `null` in the JSON API and a gap or a dash on the screen.
- **A page is a promise.** It lives in PostgreSQL until it is sent or cancelled for a recorded reason. A failing channel, lookup or restart delays it.
- **Late access log lines keep their own minute.** There is no backfill command.
- **Tracked containers** are Compose services, containers labelled `raedar.app`, and standalone ones with restart policy `always` or `unless-stopped`. One-off containers stay out.
- **A deploy is one event** with its container steps folded in. Crashes, OOM kills and unexpected stops stay events of their own.
- **One live screen.** Objects open in place; there is no navigation, sidebar or second page. Check every UI change at 390 px and 1440 px, light and dark.
- **Read-only toward the host.** The Docker client only sends `GET`, and works through a socket proxy that allows nothing else.

## Traps

- Released migrations are frozen. A schema change is a new file in `internal/store/migrations/`, and it runs unattended at the next start.
- The rules run at :15, the second the aggregator flushes. Read request counts through `routeWindows`, which joins stored and unwritten minutes.
- An outbound request error contains its URL, and that URL can contain the bot token. Log it through `notify.SafeError`.
- Docker's event stream drops and reconnects routinely. Recording an event must be safe to repeat.
- Examples in code, tests and docs use invented names (`shop`, `example.com`), never those of a real host.

## Releases

[CONTRIBUTING.md](CONTRIBUTING.md#releases) has the steps. A `v*` tag deploys to production by itself; tagging and pushing are the owner's call. User-visible changes go under `## [Unreleased]` in `CHANGELOG.md`.
