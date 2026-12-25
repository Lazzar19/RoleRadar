# RoleRadar

[![Go](https://img.shields.io/badge/Go-1.27.1-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![CI](https://github.com/Lazzar19/RoleRadar/actions/workflows/ci.yml/badge.svg)](https://github.com/Lazzar19/RoleRadar/actions/workflows/ci.yml)

**Self-hosted job alerts that score postings against your profile and ping you on Telegram.**

RoleRadar is a single Go process backed by PostgreSQL. It polls public job boards and optional mail feeds (LinkedIn and HelloWorld job alerts), scores each posting with configurable rules (plus optional LLM fact extraction), and sends Telegram messages to one user. Status: **self-hosted**, **single-user**, **experimental** — built for personal use, not a managed SaaS.

## Supported sources

| Mechanism | Types |
| --- | --- |
| Scheduled polling | `greenhouse`, `lever`, `ashby`, `smartrecruiters`, `career` (HTTPS JSON feed) |
| Job alert email | `email` (IMAP via `MAILBOX_URL`); accepts alerts from LinkedIn and HelloWorld (`helloworld.rs`) senders |
| Manual link entry | Telegram `/add` (stores the URL without fetching it) |

Some career sites have no public API or permitted automated feed. RoleRadar does not crawl them. Use `/add` and paste the posting text in a reply.

`/add` accepts `linkedin.com` and `helloworld.rs` links, plus `boards.greenhouse.io` / `job-boards.greenhouse.io`, `jobs.lever.co`, `jobs.ashbyhq.com`, and `jobs.smartrecruiters.com` when an enabled source of that type is configured. URLs with a username or password are rejected.

## Features

| Feature | Benefit |
| --- | --- |
| Multi-source ingestion | One queue for Greenhouse, Lever, Ashby, SmartRecruiters, JSON feeds, and mail |
| Candidate profile in Postgres | Versioned preferences drive scoring |
| Rule-based matching | Works without `LLM_API_KEY`; weighted role, skills, experience, location, company, normalized to 0–100 |
| Veto rules | Excluded roles, non-software titles, and excluded companies are never sent |
| Optional LLM extraction | OpenAI-compatible API returns quoted facts; rules still decide the score |
| Daily token cap | `EXTRACT_DAILY_TOKENS` limits model spend per UTC day |
| Telegram workflow | Previews for link-only jobs; scored messages with inline feedback; `/health` and `/retry` |
| Feedback labels | Interesting, not relevant, save for later, already applied — stored only, no auto-tuning |
| Delivery timing | Postings outside Serbia wait until 20:00 Europe/Belgrade |
| Duplicate suppression | The same title and company is not notified twice; a Serbia copy can replace a pending non-Serbia copy |
| Postgres task queue | Retries, lock recovery, workers in one process |
| CLI tools | `compare` (current vs proposed weights) and `explain <job-id>` (why a job would or would not notify) |
| Compose backups | Daily `pg_dump` to a volume, 14-day retention |

## How it works

1. Migrations run, then sources from `SOURCES` are upserted into the database.
2. The scheduler checks every 30 seconds and enqueues board and mailbox polls when their interval plus jitter has elapsed.
3. Workers fetch postings and upsert jobs; every stored job enqueues a match task when an active profile exists.
4. Matching optionally extracts facts, then applies rule weights, veto rules, and `MATCH_THRESHOLD`. Jobs without a full description become previews.
5. Before a notification is stored, same-role duplicates are suppressed and a delivery time is chosen: Serbia or unknown location now, other known locations at 20:00 Europe/Belgrade.
6. The bot long-polls Telegram and delivers due notifications to `TELEGRAM_USER_ID`.
7. You reply with text on previews or tap feedback buttons; labels feed `go run . compare`.

Details: [docs/architecture.md](docs/architecture.md).

## Quick start

### Prerequisites

- Docker with Compose v2
- A Telegram bot token ([@BotFather](https://t.me/BotFather))
- Your numeric Telegram user id (e.g. from `@userinfobot`)

### Linux / macOS

```sh
git clone https://github.com/Lazzar19/RoleRadar.git
cd RoleRadar
cp .env.example .env
```

Edit `.env`: set `TELEGRAM_TOKEN`, `TELEGRAM_USER_ID`, and a non-default `POSTGRES_PASSWORD` if the host is shared. Without `TELEGRAM_TOKEN` the process runs but the bot does not start.

```sh
docker compose up -d --build
curl -fsS http://127.0.0.1:8080/health
curl -fsS http://127.0.0.1:8080/ready
docker compose logs -f app
```

The bundled `compose.yaml` polls a fixed list of boards (Datadog, Databricks, Cloudflare, Elastic, MongoDB, GitLab, Grafana Labs, Cockroach Labs, Canonical, Tenstorrent, Jane Street, JetBrains, Nordeus on Greenhouse; Palantir on Lever; Perplexity and Snowflake on Ashby; Endava and Wise on SmartRecruiters) plus the `linkedin-alerts` mailbox. To change it, edit the `SOURCES` block in `compose.yaml`.

Insert an active candidate profile before match notifications make sense:

```sh
docker compose exec -T postgres psql -U scout -d scout <<'SQL'
INSERT INTO candidate_profiles (name, profile_data, profile_version, active) VALUES (
  'me',
  '{"preferred_roles":["software engineer intern"],"role_synonyms":[],"preferred_skills":["go","c++"],"additional_skills":[],"preferred_locations":[],"preferred_companies":[],"excluded_companies":[],"excluded_roles":[],"experience_level":"intern"}',
  1, true);
SQL
```

Then message your bot, run `/help`, and try `/add` with an allowed URL. See [docs/operations.md](docs/operations.md#candidate-profile).

Stop / teardown (keeps volumes):

```sh
docker compose stop
docker compose down
```

### Windows (PowerShell)

```powershell
git clone https://github.com/Lazzar19/RoleRadar.git
cd RoleRadar
Copy-Item .env.example .env
```

Edit `.env`, then:

```powershell
docker compose up -d --build
curl.exe -fsS http://127.0.0.1:8080/ready
```

Stop / teardown:

```powershell
docker compose stop
docker compose down
```

## Telegram setup

1. Create a bot with BotFather; copy the token into `TELEGRAM_TOKEN`.
2. Set `TELEGRAM_USER_ID` to your numeric id. Only that user and chat receive commands and notifications.
3. Optional: set `TELEGRAM_API_BASE` if you use a Telegram API proxy (default `https://api.telegram.org`).

### Commands

| Command | Action |
| --- | --- |
| `/start`, `/help` | Short usage text |
| `/profile` | Show active candidate profile |
| `/status` | Open jobs, pending notifications, profile name |
| `/sources` | List configured sources and last check time |
| `/health` | Pending, overdue, and failed notification counts plus the source list |
| `/retry [hours]` | Put failed notifications from the last N hours back in the queue (default 24, range 1–168) |
| `/add <url>` | Save one allowed http(s) URL as a preview job (no HTTP fetch) |
| `/feedback …` | Record feedback when replying to a notification message |

Reply to a **preview** message with the full posting text to score it.

### Buttons

Interesting, Not relevant, Save for later, Already applied — each stores one feedback row.

### Preview vs evaluated

- **Preview** (`NOTIFY_PREVIEW`, default on): for jobs without a full description. `/add` creates a preview directly; previews from mail alerts are sent only if the title matches a software role, is not excluded, and the location is allowed. HTML body from `PreviewText` in `internal/notify/message.go`.
- **Evaluated** (`NOTIFY_EVALUATED`, default on): sent when rules produce a score at or above `MATCH_THRESHOLD` and no veto applies.

Example evaluated message (format only; not a live screenshot):

```text
MATCH 82/100

<title as link>
Company: …
Location: …

<posting summary>
Posted: YYYY-MM-DD

Source: …
Open posting
```

Long polling is used; no webhook or TLS setup is required on your server.

## Configuration

All settings come from environment variables; only `DATABASE_URL` is required. Full tables and the `SOURCES` schema: [docs/configuration.md](docs/configuration.md). `.env` is gitignored; never commit secrets.

**Docker Compose caveat:** `compose.yaml` forwards only `TELEGRAM_TOKEN`, `TELEGRAM_USER_ID`, `TELEGRAM_API_BASE`, `MAILBOX_URL`, `LLM_*`, `EXTRACT_*`, `NOTIFY_PREVIEW`, `NOTIFY_EVALUATED`, and `GREENHOUSE_INTERVAL` from `.env`. `SOURCES` is embedded in `compose.yaml`, `TASK_TIMEOUT` is fixed to `10m` there, and other variables (`MATCH_*`, worker settings, other intervals and jitters, API bases, `MAILBOX_BACKFILL_DAYS`) keep their code defaults unless you add them to `compose.yaml`. Running the binary directly reads every variable.

| Group | Key variables |
| --- | --- |
| Database | `DATABASE_URL`, `POSTGRES_PASSWORD` (Compose) |
| HTTP | `PORT` (default `8080`) |
| Telegram | `TELEGRAM_TOKEN`, `TELEGRAM_USER_ID`, `TELEGRAM_API_BASE` |
| Sources | `SOURCES`, `MAILBOX_URL`, `*_INTERVAL`, `*_JITTER`, `MAILBOX_BACKFILL_DAYS` (default 7), API bases |
| Workers | `WORKER_COUNT`, `TASK_TIMEOUT` (default `2m`), `TASK_MAX_ATTEMPTS`, … |
| Matching | `MATCH_WEIGHT_*`, `MATCH_THRESHOLD` |
| LLM | `LLM_API_KEY`, `LLM_API_BASE`, `LLM_MODEL`, `EXTRACT_*` |
| Notifications | `NOTIFY_PREVIEW`, `NOTIFY_EVALUATED` |

## Sources

Polling intervals:

| Types | Default interval |
| --- | --- |
| `greenhouse`, `lever`, `ashby`, `smartrecruiters` | 1h (+ up to 10m jitter) |
| `email` | 5m (+ up to 1m jitter) |
| `career` | 6h (+ up to 30m jitter) |

`/add` uses the internal `manual` source and is not polled. Career `feed_url` must be HTTPS, and `linkedin.com` / `helloworld.rs` are rejected as automatic feeds. See [docs/configuration.md](docs/configuration.md#sources-json).

## Matching and weights

Default weights: role 30, skills 30, experience 20, location 10, company 10. Default `MATCH_THRESHOLD` is **70**. Each known criterion earns 0 up to its weight; the overall score is `earned / known weights × 100`, rounded, so unknown criteria do not count against a posting and the weights do not need to sum to 100. Excluded roles, non-software titles, and excluded companies block notification regardless of score.

Feedback does not change weights. To experiment (needs `DATABASE_URL`):

```sh
PROPOSED_MATCH_THRESHOLD=80 go run . compare
```

`compare` prints how many labeled jobs the current vs proposed rules would notify, counting only Interesting and Not relevant labels. It does not write to the database.

To see why one stored job would or would not be sent:

```sh
go run . explain <job-id>
```

It prints the decision kind, notify flag, overall and per-criterion scores, delivery time, and same-role notifications. It does not write, enqueue, or call Telegram.

## Operations

- Run **one** app instance per database.
- Published ports: app `127.0.0.1:8080`, Postgres `127.0.0.1:5433`.
- Default `POSTGRES_PASSWORD=scout` is for local use only; the database and user are also named `scout`.

[docs/operations.md](docs/operations.md) · [docs/backup-and-recovery.md](docs/backup-and-recovery.md)

## Development and testing

Go 1.27.1. Main dependencies: `jackc/pgx/v5`, `pressly/goose/v3`, `emersion/go-imap`.

```sh
go build ./...
go vet ./...
go test ./...
gofmt -l .
```

Integration tests need PostgreSQL 17 and skip when `DATABASE_URL` is unset. See [docs/development.md](docs/development.md).

## Project layout

```text
main.go                  # process entry, compare and explain subcommands
internal/config/         # environment parsing and SOURCES validation
internal/source/         # board adapters, career JSON, IMAP alerts, /add allowlist
internal/pipeline/       # apply snapshots, mail ingest, matching, duplicates, delivery time
internal/match/          # weighted rules, vetoes, summaries
internal/extract/        # optional OpenAI-compatible fact extraction
internal/notify/         # Telegram delivery, commands, feedback
internal/schedule/       # poll scheduling
internal/worker/         # queue workers
internal/store/          # SQL, queue, migrations (goose)
internal/health/         # /health and /ready
prompts/                 # extraction prompt
deploy/backup.sh         # daily pg_dump loop
docs/                    # architecture, configuration, operations, backups, troubleshooting
```

## Troubleshooting

[docs/troubleshooting.md](docs/troubleshooting.md) — `/ready`, bot delivery, sources, mailbox secrets, queue locks.

## Privacy

| Topic | Behavior |
| --- | --- |
| When the LLM runs | Only if `LLM_API_KEY` is set and description length ≥ `EXTRACT_MIN_CHARS` (and ≤ cap) |
| What is sent | Title plus capped posting text; system prompt from `prompts/extract-posting-v1.md` — no profile or threshold |
| Token cap | `EXTRACT_DAILY_TOKENS` per UTC day in Postgres; `0` disables the cap |
| Stored data | Jobs, evaluations, optional extraction JSON, notifications, feedback, profiles, queue, raw mail metadata |
| Mailbox | IMAP credentials from `MAILBOX_URL` or `secret_env`; message bodies processed for LinkedIn and HelloWorld alerts |
| Backups | Custom-format dumps include the same sensitive data as the database |

## Project status

| Implemented | Not implemented |
| --- | --- |
| Board and mail polling, `/add`, scoring, Telegram, feedback, compare and explain CLI, Compose backups | Multi-user auth, web UI, profile editing in Telegram, automatic weight learning from feedback, Prometheus metrics |

## Contributing

[CONTRIBUTING.md](CONTRIBUTING.md) · [SECURITY.md](SECURITY.md)

## License

[MIT](LICENSE) — Copyright 2026 Lazar Nikolic
