# Grantvera

Grant opportunity search for the Pubvera platform. A small Go HTTP server that
serves a single-page frontend and forwards searches to the `grants-pp-cli`
binary, which talks to Grants.gov, NIH RePORTER and NSF. The image builds that
CLI itself from one pinned printing-press-library commit; no binary is kept in
this repository.

Part of the eight-app Pubvera suite. Runs behind Caddy in production, which
protects `/api/*` with `forward_auth`. The same three searches are also offered
to Claude as MCP tools at `/mcp`; see [MCP endpoint](#mcp-endpoint-claude).

## Requirements

- Go 1.26 (matches the Docker builder stages)
- Docker and Docker Compose for deployment
- For local runs only: a `grants-pp-cli` binary, built from the same commit the
  Dockerfile pins (see [The CLI](#the-cli))

## Configuration

All configuration is environment variables. None is mandatory: the app starts
and serves searches with all of them unset.

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8095` | Listen port, bound on `0.0.0.0`. Matches the Dockerfile `EXPOSE`/`HEALTHCHECK` and the compose file. |
| `CLI_BIN` | `./grants-pp-cli` | Path to the child CLI binary. Set to `/app/grants-pp-cli` inside the image. |
| `CLI_MAX_CONCURRENT` | `4` | Child CLI processes allowed to run at once. `0` or negative disables the bound and logs a `WARN` line at startup; an unparseable value falls back to the default. |
| `SUPABASE_URL` | empty | Browser-side Supabase URL, served via `/config.json`. |
| `SUPABASE_PUBLISHABLE_KEY` | empty | Supabase **publishable** key. Never the secret key — this one is designed to be visible in a browser, and Row Level Security protects the data. |

If either Supabase variable is missing, **both** are served as empty strings and
the page runs in unauthenticated mode. This is deliberate, not a failure state.

## Endpoints

| Path | Method | Request body |
| --- | --- | --- |
| `/api/search` | POST | `query`, `closing_before`, `agency`, `rows` |
| `/api/nih` | POST | `query`, `min_amount`, `year`, `rows` |
| `/api/nsf` | POST | `query`, `min_amount`, `rows` |
| `/mcp` | POST | MCP JSON-RPC (Streamable HTTP, stateless); see [MCP endpoint](#mcp-endpoint-claude) |
| `/healthz` | GET | — returns `ok` |
| `/config.json` | GET | — Supabase bootstrap |
| `/` | GET | — serves `index.html` |

`/config.json` sits outside `/api/` on purpose. Caddy guards `/api/*` with
`forward_auth`, and the page needs this config *before* it can sign anyone in;
serving it from a protected path would make the requirement circular.

### Request limits

- Request body: 64 KiB maximum.
- `rows`: defaults to 15, maximum 100. A value above the maximum is **rejected
  with 400**, not clamped — a caller asking for 500 rows should learn it cannot
  have them rather than silently receive 100.
- `rows` of zero or negative is treated as unset and becomes the default.
- `query` is trimmed, must not be empty, and must not start with `-`. The CLI
  reads the query as a positional argument, so a leading dash would be parsed
  as a flag.
- `closing_before` (search) must be a real date in the form `YYYY-MM-DD`, and
  `agency` must be one of the codes in the page's agency select: `NSF`, `HHS`,
  `DOD`, `DOE`, `DOC`, `NASA`, `EPA`, `USDA`, `ED`. Anything else is a `400`.
- Grants.gov matches agency codes exactly, so a department is searched with all
  its sub-agency codes (`HHS|HHS-NIH11|...`). The server reads that list from
  Grants.gov at most once a day and falls back to a built-in one (`opengrants.go`).
- With `closing_before` the CLI is asked for 1,000 rows, more than all open
  opportunities, because it applies the date to the rows it fetched. The result is
  cut to `rows`, and `closing_matches` says how many passed the date.
- Unknown JSON fields are rejected, so a typo like `row` instead of `rows` is
  reported rather than silently defaulted.
- Trailing data after the JSON object is rejected.

### Status codes worth distinguishing

| Code | Meaning | What to do |
| --- | --- | --- |
| `400` | Malformed or out-of-range request | Fix the request. |
| `502` | The child CLI failed | Check `docker logs grantvera`; stderr is recorded there, never sent to the client. |
| `503` | No free CLI slot within 3 s | Retry; a `Retry-After: 30` header is sent. Raising `CLI_MAX_CONCURRENT` is a last resort — see below. |

A 503 and a 502 must not be confused: 502 says the CLI broke, 503 says the
server is full and the same request will work shortly.

### Timeouts

- A single CLI run is bounded at 120 s.
- The server write timeout is derived from that budget (CLI timeout + 30 s), so
  a slow but legitimate search is not cut off mid-response.
- Read header 10 s, read body 30 s, idle 120 s.

## MCP endpoint (Claude)

`/mcp` offers the three searches as MCP tools, so Claude (web, desktop and the
mobile apps) can call them as a custom connector. The code is in `mcp.go`; the
protocol is handled by the official Go SDK, `github.com/modelcontextprotocol/go-sdk`.

| Tool | Same as | Reads |
| --- | --- | --- |
| `search_open_grants` | `/api/search` | open Grants.gov opportunities |
| `search_nih_awards` | `/api/nih` | awarded NIH grants |
| `search_nsf_awards` | `/api/nsf` | awarded NSF grants |

All three are read-only (`readOnlyHint: true`). They build their CLI arguments
with the same functions as the `/api` handlers (`searchArgs`, `nihArgs`,
`nsfArgs`), so the request limits above apply unchanged, and an invalid request
comes back as a tool error (`isError: true`) with the same message.

Transport: Streamable HTTP, **stateless** (no `Mcp-Session-Id`; `GET` and
`DELETE` answer `405`) with plain JSON responses. One POST is one complete call,
so a restart or deploy loses nothing.

### Access control

`/mcp` has no sign-in. Claude connects from Anthropic's servers, not from the
user's device, so the page's Supabase session cannot reach it.

- **Caddy admits `/mcp` only from Anthropic's published egress range,
  `160.79.104.0/21`.** Caddy sits behind Cloudflare, so the check must use the
  client IP Cloudflare reports, and Caddy must trust that header only from
  Cloudflare's own ranges (`trusted_proxies`). Otherwise anyone who reaches the
  origin directly could forge it.
- The Cloudflare rate-limit rule covers `/mcp` as well as `/api`.
- Remaining exposure, accepted on purpose: anyone using Claude who knows the URL
  can call the tools. They only read public, keyless data.

Limits on top of the `/api` ones:

- MCP calls take one of **2** MCP slots (`mcpCLISlots`) before one of the shared
  CLI slots, so the web page always keeps at least two slots for itself. A call
  that finds both MCP slots busy for 10 s (`mcpSlotWait`) fails as busy.
- One tool result is at most **140,000 bytes** (`mcpMaxResultBytes`); claude.ai
  accepts about 150,000 characters. A larger result fails with a message telling
  Claude to ask for fewer rows; the largest measured CLI output is 42,551 bytes.
- Request body 64 KiB (`413` above it).
- A POST a browser marks as cross-site is refused with `403`.

NSF `min_amount` (measured on the live server, 2026-12-01):

- The NSF CLI applies `--min-amount` to the `rows` best-ranked matches only
  (`--min-amount applies only to the top 2 ranked NSF results of 22 matches`),
  so "5 awards of at least 500000" used to return one. The `/api/nsf` endpoint
  still behaves this way. The **MCP tool** asks the CLI for `maxRows` (100)
  whenever `min_amount` is set and cuts the filtered list to the rows asked for
  (`limitNSFAwards`), so it returns up to `rows` awards that all qualify.
- `min_amount` is inclusive: an award of exactly 500000 passes `min_amount=500000`.
- One NSF search examines about 150 awards (`relevance.examined` in the
  result: 6 pages of 25). A short or empty list does not prove that no such
  award exists; the tool descriptions say so.
- The CLI's own help says `--rows` has a maximum of 25. That is not enforced:
  `--rows 100` returned 100 awards.

Logged like any CLI run (`cli: ok ...`), plus `mcp: busy`, `mcp: <error>` and
`mcp: fail ... err=result_limit` lines. These lines carry no query text,
except that a logged CLI error (`stderr=`) can repeat the NSF request URL, keyword
included, when NSF cannot be reached.

### Connect Claude

claude.ai → **Customize → Connectors → Add custom connector**, URL
`https://grantvera.pubvera.com/mcp`, no sign-in.

### Check the live endpoint

Caddy refuses every address outside Anthropic's range, so check the container
itself, on the server. The server is stateless, so `tools/list` needs no
`initialize` first:

```
curl -s -X POST http://127.0.0.1:8095/mcp -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

From any other address the public URL must answer `403` (refused by Caddy).

## Concurrency

The default of four CLI slots is measured, not chosen for roundness. The host
is a two-core CX23; a single CLI run peaks near 12% of one core, so saturation
arithmetic points to roughly sixteen concurrent runs. Sixteen is the saturation
point, not the safe one: seven other Pubvera apps share the same two cores, and
a saturated host makes Docker's healthcheck queue behind the very work it is
meant to check.

Before raising `CLI_MAX_CONCURRENT`, read the `wait_ms` field in the logs. It
separates "we are out of slots" from "the upstream API is slow" — the two look
identical from outside and need opposite fixes.

## Logging

Every CLI run logs one line:

```
cli: ok cmd=search wait_ms=0 elapsed_ms=1843 bytes=20114
```

- `cmd` is the subcommand only. User query text is never logged.
- `wait_ms` is time spent queueing for a slot.
- `elapsed_ms` is the CLI's own runtime.
- `bytes` is the response size. A run that still succeeds but suddenly returns
  far less than usual is the earliest sign of a quota being enforced or an
  upstream API degrading.

CLI stderr goes to the log — trimmed and capped — including on successful runs,
because the CLI reports its rate-limit and retry warnings there. It is never
sent to the client: it is operator information.

CLI output is bounded in memory:

- stdout: 1 MiB. A run that writes more is killed, logged as
  `cli: fail ... err=stdout_limit limit=1048576`, and the request gets a `502`
  with `CLI output too large`; truncated JSON is never returned.
- stderr: the first 64 KiB are kept for the log; the rest is read and
  discarded so the child never blocks, and the log line gets
  `stderr_truncated=true`.

The limits are based on sizes measured on 2026-10-16 (query "cancer",
rows=100): search 35466, nih 42551, nsf 35015 bytes of stdout, about 41.6 KiB
at most. With four CLI slots the worst case is about 4.3 MiB.

## Local development

```
go build ./... && go test ./...
go run .
```

Then open `http://localhost:8095`. The CLI binary must be reachable; set
`CLI_BIN` if it is not at `./grants-pp-cli`.

## The CLI

The Dockerfile builds `grants-pp-cli` with `go install` from one pinned
printing-press-library commit, set by the global `ARG PP_LIBRARY_COMMIT` line,
and stamps that commit on the image as the label `org.pubvera.cli.commit`.

To get the same CLI for a local run, use the commit from that line:

```
go install github.com/mvanhorn/printing-press-library/library/health/grants/cmd/grants-pp-cli@<commit>
```

To move to a newer CLI, change the commit on that one line. Before merging,
compare the new CLI's `version` and the output of a stable query against the
running one, so any difference is known and explained.

CI builds the image before pushing and fails if the label does not match the
commit in the Dockerfile, so an image that cannot say which upstream commit its
CLI came from never reaches `:latest`.

The CLI used to be a pre-built binary in `bin/`, produced by `vendor-cli.sh`
and stored with Git LFS. Both were removed; the old copies remain only in the
history.

## Deployment

Pushing to `main` triggers CI: formatting, vet, test, govulncheck, inline JS
check, the CLI label check, build, push to GHCR. Wait for green before
deploying.

```
ssh root@178.105.220.79
cd /opt/pubvera/pubvera-grantvera
docker inspect grantvera --format '{{.Image}}'
docker compose pull
docker compose up -d
docker inspect grantvera --format '{{.Image}}'
docker inspect grantvera --format '{{index .Config.Labels "org.opencontainers.image.revision"}} cli={{index .Config.Labels "org.pubvera.cli.commit"}}'
```

The proof of a deploy is that the two image IDs **differ** — not that the
container is running. A container that is up may well be running the old image.
The last line shows which app commit and which CLI commit are actually live;
the first must match `git rev-parse HEAD` locally.

The Alpine base is pinned to a specific minor so two builds made on different
days share the same base. Moving to a newer minor is a deliberate change.

## Updating pinned CDN scripts (SRI)

Two third-party scripts are loaded from a CDN with a pinned Subresource
Integrity hash. If the file and the hash differ, the browser refuses the
script, so the version and the hash must always change together.

| Script | Where the hash lives | Version |
| --- | --- | --- |
| `xlsx-js-style` (Excel export) | `index.html`, the `<script … integrity="…">` tag | `1.2.0` |
| `@supabase/supabase-js` UMD (sign-in) | `index.html`, the `s.integrity = '…'` line in the loader | `2.117.0` |

Verified on 2026-10-16: for both scripts the hash in the code equals the sha384
of the file the CDN serves.

To upgrade one of them:

1. Change the version in the URL.
2. Compute the new hash from the exact file the CDN serves at that URL:

```
   curl -s -o new.js "https://cdn.jsdelivr.net/npm/<package>@<version>/<path>"
   printf 'sha384-' && openssl dgst -sha384 -binary new.js | openssl base64 -A && echo
```

3. Replace the old hash with the printed value, including the `sha384-`
   prefix, in the same place in the code.
4. Run `node tools/sri_test.js` (in Git Bash: `node.exe`); CI runs the same
   check in the JS test step.

Never copy a hash from another version or from a web page: compute it from the
file.
