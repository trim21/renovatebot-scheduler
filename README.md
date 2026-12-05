# renovatebot-scheduler

A webhook-driven scheduler that runs [Renovate](https://github.com/renovatebot/renovate) against
[Forgejo](https://forgejo.org/) repositories.

Renovate on its own has no daemon: it runs once and exits. This service listens to Forgejo
webhooks, decides which events deserve a Renovate run, merges bursts of events per repository, and
executes Renovate in its own container (or as a child process) with a bounded concurrency.

It also provides a small web UI for signing in with Forgejo, enabling repositories (and registering
their webhooks automatically), triggering, disabling and deleting repositories, and browsing run
history with logs.

## How it works

```
Forgejo ──webhook──▶ /webhook/{token} ──▶ signature ──▶ delivery dedup ──▶ filter ──▶ per-repo queue
                                                                                          │
                                                                      debounce ──▶ Renovate run
                                                                                          │
                                                                      run record + log ──▶ SQLite
```

- **Per-repository webhook.** Enabling a repository creates a Forgejo webhook of type `forgejo` with
  a random secret; the same secret is embedded in the webhook URL and used for HMAC verification.
- **Event filtering.** Only default-branch pushes, PR opens/updates, and comments that mention the
  bot trigger a run (see [Trigger rules](#trigger-rules)).
- **No feedback loops.** Every event whose sender is the bot account is ignored, so Renovate's own
  pushes, pull requests and dashboard edits cannot trigger another run.
- **Delivery dedup.** Forgejo retries are dropped by `X-Forgejo-Delivery` within a 10-minute window.
- **Per-repository serialization.** Each repository has one worker: `debounce → running → idle`.
  Events arriving during the debounce window reset the timer; events arriving while a run is
  executing queue exactly one follow-up run, so nothing is lost.
- **Bounded parallelism.** `CONCURRENCY` caps how many Renovate processes run at the same time
  across different repositories.
- **Retries.** Failed runs are retried `MAX_RETRIES` times with linear `RETRY_BACKOFF` backoff. A
  non-zero exit code means Renovate failed; a run error means it could not execute at all.
- **Commit status.** A run reports its outcome as a Forgejo commit status with context `renovate`:
  on the pushed commit for a default-branch push, or on the default branch head for manual and
  scheduled runs. The status links to the run page; Forgejo shows the latest status per context.

## Trigger rules

| Event | Trigger |
| --- | --- |
| `push` to the repository's default branch | yes |
| `push` that deletes a branch | no |
| `push` to any other branch | no |
| `pull_request` / `pull_request_sync`, action `edited`, `changes.body` present, PR author is `BOT_USER` | yes |
| `pull_request_sync`, action `synchronized`, PR author is `BOT_USER` | yes |
| any other `pull_request` / `pull_request_sync` event | no |
| `issue_comment`, action `created`, body mentions `@<BOT_USER>` | yes |
| `issues`, action `edited`, `changes.body` present, issue author is `BOT_USER` | yes (Dependency Dashboard checkbox click) |
| any other `issues` event | no |
| `ping` and everything else | no |
| any event sent by `BOT_USER` | never |

Comment commands are forwarded as-is; Renovate decides whether `@bot rebase`, `@bot retry` or
`@bot recreate` is meaningful.

## Scheduling

Three sources of runs feed one queue:

- **Webhooks** — the table above.
- **Periodic runs** — every 10 minutes the scheduler looks for enabled repositories whose last run
  (`runs.started_at`) is older than `SCHEDULE_INTERVAL` and that have nothing queued, and queues
  them with trigger `schedule`. Repositories that never ran are queued on the first scan after
  startup. Set `SCHEDULE_INTERVAL=0` to disable.

Queued work lives in the `queue` table, one row per repository: an event moves the due time
(`DEBOUNCE`) and the trigger of that row, so a burst of events results in one run, and an event that
arrives while the repository is running marks the row for exactly one more run. Because the row is
written before the run starts, pending work survives a restart and nothing queued is lost on
shutdown.

The dispatcher claims a due row with an atomic update before running it and keeps the claim alive
with heartbeats; a claim whose owner stopped heartbeating is returned to the queue. This is what
would let several instances share one queue, although the SQLite backend is meant for a single
instance.

## Requirements

- A Forgejo instance reachable from this service, and this service reachable from Forgejo (the
  webhook URL is derived from `BASE_URL`).
- A dedicated bot account with a personal access token (`RENOVATE_TOKEN`) that can write to the
  repositories Renovate should manage.
- An OAuth2 application registered on Forgejo for the admin UI.
- Either access to the Docker socket (default `docker` runner) or a `renovate` binary in the same
  container (`system` runner).

## Quick start

1. Create a bot account (for example `renovate-bot`) and a personal access token for it. It needs
   read/write access to the repositories Renovate will manage.
2. On Forgejo go to **Settings → Applications → Create OAuth2 Application**:
   - Redirect URI: `https://renovate.example.com/oauth/callback` (exact match, no trailing slash)
   - Forgejo does not implement OAuth scopes: the token this service receives has the full rights of
     the user who signs in. It is kept in memory only and used solely to manage webhooks.
3. Copy `compose.yaml`, fill in `BASE_URL`, `FORGEJO_URL`, `OAUTH_CLIENT_ID`, `OAUTH_CLIENT_SECRET`,
   `RENOVATE_TOKEN` and `ALLOWED_USERS`.
4. Start it:

   ```sh
   DOCKER_SOCKET_GID="$(stat -c '%g' /var/run/docker.sock)" docker compose up -d
   ```

5. Open `BASE_URL`, sign in with a Forgejo account listed in `ALLOWED_USERS`, and enable the
   repositories to watch. Enabling requires admin permission on that repository, because a webhook
   has to be created.

The service exposes `GET /healthz` for liveness checks.

## Configuration

### Core

| Variable | Default | Description |
| --- | --- | --- |
| `ADDR` | `:8080` | Listen address. |
| `BASE_URL` | required | Public URL of this service, e.g. `https://renovate.example.com`. Must be reachable from Forgejo. `https://` enables secure cookies. A path prefix is not supported by the server itself; strip it in the reverse proxy while keeping it in `BASE_URL`. |
| `FORGEJO_URL` | required | Forgejo base URL, no trailing slash. |
| `OAUTH_CLIENT_ID` | required | OAuth2 application client ID. |
| `OAUTH_CLIENT_SECRET` | required | OAuth2 application client secret. |
| `RENOVATE_TOKEN` | required | PAT of the bot account Renovate runs as. |
| `BOT_USER` | resolved from `RENOVATE_TOKEN` | Bot account login. Events sent by this user never trigger runs. |
| `ALLOWED_USERS` | empty | Comma-separated logins allowed to sign in to the UI. When empty, only `BOT_USER` can sign in. |
| `DATA_DIR` | `data` | Directory for the SQLite database. |

### Scheduling

| Variable | Default | Description |
| --- | --- | --- |
| `DEBOUNCE` | `20s` | Quiet period after an event before a repository's run starts. |
| `RUN_TIMEOUT` | `30m` | Hard timeout for one Renovate run. |
| `SHUTDOWN_TIMEOUT` | `5m` | How long to wait for in-flight runs on shutdown. |
| `CONCURRENCY` | `2` | Maximum concurrent Renovate runs across all repositories. |
| `MAX_RETRIES` | `2` | Retries after a failed run. |
| `RETRY_BACKOFF` | `1m` | Backoff between retries, multiplied by the attempt number. |
| `SCHEDULE_INTERVAL` | `24h` | Maximum time between runs of one repository. `0` disables periodic runs. |
| `RUN_RETENTION` | `168h` | How long finished runs (with their log) are kept. `0` keeps them forever. |

### Runner

| Variable | Default | Description |
| --- | --- | --- |
| `RUNNER` | `docker` | `docker` or `system`. |

#### `RUNNER=docker`

Renovate runs in a short-lived container created through the Docker Engine API. The scheduler
container needs access to `/var/run/docker.sock`.

| Variable | Default | Description |
| --- | --- | --- |
| `DOCKER_HOST` | from environment | Docker socket or API endpoint. Empty means the SDK default (`unix:///var/run/docker.sock`). |
| `RENOVATE_IMAGE` | `ghcr.io/renovatebot/renovate:latest` | Renovate image. Pin a concrete version for reproducible runs. |
| `RENOVATE_PULL` | `missing` | `missing` (pull only when absent), `always`, or `never`. |
| `RENOVATE_MOUNTS` | `renovate-cache:/tmp/renovate/cache` | Comma-separated `source:target[:ro]` mounts. A source starting with `/` is a bind mount resolved on the Docker host; anything else is a named volume. `-` disables mounts. |
| `RENOVATE_UID` / `RENOVATE_GID` | image `USER` | Account the Renovate container runs as, and the owner of its writable mounts. Zero means "use the image's `USER`" (the official image runs as uid `12021`); setting it pins both to the same uid, so the mounts stay writable for the container. |
| `RENOVATE_LOG_LEVEL` | `info` | `LOG_LEVEL` passed to Renovate. |
| `RENOVATE_LOG_FORMAT` | `json` | `LOG_FORMAT` passed to Renovate: `json` or `pretty`. |

Writable mounts are handed to the Renovate user with a one-off root container (`chown -R`) before
the first run that uses them. Docker creates missing bind sources and named volumes as `root`, and
the container runs as a non-root user, so without this the first run fails with `EACCES` on
`/tmp/renovate/cache`. Bind mount sources are host paths; the directory has to be writable by the
Renovate uid on the host after the chown.

#### `RUNNER=system`

Renovate runs as a child process of the scheduler. Use this when the scheduler binary is baked into
the Renovate image itself, so a run costs a process instead of a container.

Releases publish such a combined image, built from the upstream `-full` image:

```yaml
services:
  renovate-scheduler:
    image: ghcr.io/trim21/renovatebot-scheduler:full-<renovate>-<scheduler>
    restart: unless-stopped
    ports:
      - "8080:8080"
    environment:
      BASE_URL: https://renovate.example.com
      FORGEJO_URL: https://git.example.com
      OAUTH_CLIENT_ID: change-me
      OAUTH_CLIENT_SECRET: change-me
      RENOVATE_TOKEN: change-me
      ALLOWED_USERS: alice
    volumes:
      - renovate-scheduler-data:/data

volumes:
  renovate-scheduler-data:
```

The tag starts with `full-`, then the Renovate version and this project's version, e.g.
`full-45.15.3-1.2.0`; only `linux/amd64` is published. The `master` branch publishes the same image as
`full-<version>-master`, `full-<major>.<minor>-master` and `full-<major>-master`. No Docker socket is
needed, and upgrading Renovate means moving to a new image tag. `renovate-image.json` holds the
Renovate version whose `-full` image the combined image is built from, and Renovate keeps that pin up
to date.

| Variable | Default | Description |
| --- | --- | --- |
| `RENOVATE_BIN` | `renovate` | Path to the Renovate executable. |
| `RENOVATE_LOG_LEVEL` | `info` | `LOG_LEVEL` passed to Renovate. |
| `RENOVATE_LOG_FORMAT` | `json` | `LOG_FORMAT` passed to Renovate: `json` or `pretty`. |

The child runs in its own process group; on timeout the whole group is killed so git and other
subprocesses die with it.

### Renovate config

Both runners accept an optional global Renovate config, injected through `RENOVATE_CONFIG_FILE`
inside the run. Use either:

| Variable | Description |
| --- | --- |
| `RENOVATE_CONFIG` | Inline config content, written to a file inside the run. |
| `RENOVATE_CONFIG_FILE` | Path readable by the scheduler, read once at startup. |

Setting both is a startup error. With the Docker runner the file is copied into the container, so
no host path has to be shared with the Renovate container; with the system runner a temporary file
is created and removed after the run.

## Storage

Everything lives in `DATA_DIR/scheduler.db` (SQLite, WAL mode):

- `repos` — repositories with their webhook id, secret and who enabled them. Disabling removes the
  webhook and stops scheduling but keeps the row and its run history; deleting removes the row and
  cascades to its runs.
- `queue` — at most one pending run per repository: trigger, due time, the commit a push event
  reports its status on, and which instance claimed it.
- `runs` — one row per run, referencing its repository: trigger, attempt, timings, exit code, error,
  and the captured log.

A run row is written when the run starts and updated when it finishes, so in-progress runs are
visible in the UI; their log is flushed every 2 seconds and the detail page polls it in place, so
the log stays scrollable while the run is still going.
Logs are capped to the last 16 MiB per run and stored on the run row itself, so pruning the row
frees the log too. Finished runs older than `RUN_RETENTION` are deleted on startup and then hourly,
per repository. Runs left `running` by a crash are marked as
`interrupted by scheduler restart` on the next startup.

## Security notes

- The Forgejo OAuth token has no scope: it equals the full rights of the signing-in user. It is kept
  in memory only, never persisted, and only used to list repositories and manage webhooks.
- Renovate never runs with a user's OAuth token. It always uses `RENOVATE_TOKEN`, so pull requests
  come from the bot account and a leaked container environment cannot hand out a user's identity.
- Only users in `ALLOWED_USERS` can sign in, and enabling a repository requires admin permission on
  it.
- The Docker socket is equivalent to root on the host. Only give this service access if you accept
  that; the non-root container user is not a security boundary here.

## Development

```sh
go build ./...
go test -race ./...
```

Generate ent code after editing `internal/ent/schema`:

```sh
go run entgo.io/ent/cmd/ent generate ./internal/ent/schema
```

Three Dockerfiles are provided: `Dockerfile` compiles inside the build stage, `Dockerfile.prebuilt`
copies a binary compiled on the CI runner, and `Dockerfile.system` bakes the binary into the upstream
Renovate `-full` image for `RUNNER=system`. Pushing to `master` publishes `standalone-master` and
`full-<renovate>-master`; pushing a `v*` tag publishes `standalone-<version>`, `standalone-latest` and
`full-<renovate>-<version>`.
