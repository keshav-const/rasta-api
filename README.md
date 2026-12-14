# Khoj API

[![ci](https://github.com/keshav-const/rasta-api/actions/workflows/ci.yml/badge.svg)](https://github.com/keshav-const/rasta-api/actions/workflows/ci.yml)

A **provenance-first cultural data API for India.** Source-attributed places *and* living
traditions (crafts, festivals, cuisines, folk sports, dance & folk theatre), where **every
claim cites the independent sources behind it** — queryable by humans and by AI agents.
Physical places are ~93% geocoded for map/radius queries. (Live counts: `/v1/stats` and
[`STATS.md`](../ts/STATS.md); the graph includes non-place cultural traditions.)

The Go service over Rasta's sourced knowledge graph. Read-only in M1; auth, plans,
rate-limiting and billing land in later milestones (see [`POSITIONING.md`](./POSITIONING.md)).

> **Why it's not generic:** the differentiator isn't "a REST API in Go" — it's a unique,
> sourced dataset served with two signals no stock travel API offers: **corroboration**
> (`trust` — how many independent sources, across how many platforms, attribute a fact; a
> coverage signal, not independently-verified truth) and **recency** (`freshness` — the date
> of its most recent source), plus geo + fuzzy search. See [`POSITIONING.md`](./POSITIONING.md)
> and [`DECISIONS.md`](./DECISIONS.md).

---

## Stack

Go 1.27 · [chi](https://github.com/go-chi/chi) router · [pgx](https://github.com/jackc/pgx)/pgxpool →
Supabase Postgres (session pooler) · `pg_trgm` for fuzzy search. Hand-written SQL in M1
(sqlc later). One JSON envelope, one error model.

## Run

```bash
cp .env.example .env     # set DATABASE_URL (Supabase IPv4 session-pooler URL)
go run ./cmd/api         # listens on :$PORT (default 8080)
curl localhost:8080/healthz
open  localhost:8080/swagger/   # interactive API docs (Swagger UI)
```

**Interactive docs:** Swagger UI is served by the binary itself at **`/swagger/`** (no
external service, no account). The OpenAPI spec is generated from the handler
annotations and committed under `docs/`. To regenerate after changing an endpoint:

```bash
go install github.com/swaggo/swag/cmd/swag@latest   # one-time
swag init -g cmd/api/main.go --parseDependency --parseInternal -o docs
```

## Response envelope

```jsonc
{ "data": <payload>, "meta": { ... } }          // success
{ "error": { "code": "not_found", "message": "" } }   // failure
```

---

## Authentication & plans

Read access works **without a key** (the `anonymous` tier), so the demo is open. A key
raises your limits and unlocks Pro features — send it as a header:

```bash
curl -H "X-API-Key: khoj_..." https://khoj-ibli.onrender.com/v1/places
# or: -H "Authorization: Bearer khoj_..."
```

The response echoes your tier in the **`X-Plan`** header; an invalid/revoked key returns
`401 invalid_key`. Keys are stored as **sha256 hashes only**. The self-serve **developer
portal (M3, shipped)** is the normal way to mint and revoke keys and watch per-key usage;
`cmd/mintkey` remains as a local/admin fallback:

```bash
go run ./cmd/mintkey -plan pro -name "my app"   # prints the raw key once
```

### Rate limits & anti-scraping

Every `/v1` request is rate-limited by plan (Upstash Redis, per-minute burst + per-day
quota). Over budget → **`429 rate_limited`** with `RateLimit-Limit` / `RateLimit-Remaining`
/ `RateLimit-Reset` + `Retry-After` headers. Limits are keyed by API key (or client IP for
anonymous). Rough tiers:

| plan | req/min | req/day | max `limit` |
|---|---|---|---|
| anonymous (no key) | 30 | 200 | 25 |
| free | 60 | 5,000 | 100 |
| pro | 600 | 100,000 | 100 |
| enterprise | 3,000 | 2,000,000 | 100 |

The tight **anonymous daily budget** + small **max page size** make bulk-scraping the graph
without a key impractical; volume needs a key (which is attributable and revocable).

### Caching

Hot `GET`s are cached in Redis for 60s and served with a strong **`ETag`** — repeats return
`X-Cache: HIT` (skipping the database), and a conditional request (`If-None-Match`) gets
`304 Not Modified`. The cache is keyed per plan; it degrades to a no-op without Redis.

## Endpoints

### `GET /healthz`
Liveness + DB reachability.

### `GET /metrics`
Operational latency snapshot: `requests_total`, a rolling window's `p50/p95/p99/max`
latency (ms), and a 2xx/3xx/4xx/5xx status breakdown. Unauthenticated (exposes timing,
no data). Every request also emits a structured JSON access log line (`request_id`,
`status`, `duration_ms`, `plan`) and echoes `X-Request-Id`.

### `GET /v1/stats`
Headline counts: places, cities, sources, claims.

### `GET /v1/places`
Filtered, ranked list of entities. Every item carries **trust** and (where applicable)
**freshness**.

| query param | meaning |
|---|---|
| `city` | destination slug (e.g. `jaipur`) |
| `country` | e.g. `India` |
| `category` | poi_category (e.g. `temple`, `restaurant`) |
| `type` | entity_type (`poi`, `festival`, `sport`, `cuisine`, …) |
| `q` | **fuzzy** name search (trigram + substring, typo-tolerant, ranked) |
| `min_sources` | only entities backed by ≥ N distinct sources |
| `min_platforms` | only entities corroborated across ≥ N distinct platforms |
| `max_source_age_days` | drop entities whose newest source is older (enduring types exempt) |
| `fresh_only=true` | drop entities whose freshness would be "stale" (band-aware) |
| `near=lat,lng` + `radius_km` | **radius search** (haversine); adds `distance_km`, sorts nearest-first |
| `bbox=minLng,minLat,maxLng,maxLat` | **map-viewport** filter |
| `sort` | `trust` \| `freshness` \| (default) recommendation score |
| `limit` (≤100) | page size |
| `cursor` | keyset cursor from a previous response's `meta.next_cursor` (default sort); preferred over `offset` |
| `offset` | offset paging (used for sorted/geo/search modes) |

On the default sort, responses include `meta.next_cursor` when more rows exist — pass it
back as `?cursor=` to page forward (keyset pagination; stable and fast at any depth).

**Example — the query no stock travel API offers:**
```
GET /v1/places?near=28.61,77.21&radius_km=2&category=restaurant&fresh_only=true&sort=trust
→ best-corroborated, currently-fresh restaurants within 2 km, nearest first
```

### `GET /v1/places/{slug}`
One entity **with all its evidence** — the "receipts": each source (platform, title,
url, creator, date), its stance, and the raw claims. The product's moat.

### `GET /v1/cities`
Destinations with a live count of the entities anchored to each.
Params: `country`, `type` (`city`|`region`), `q`, `min_places`, paging.

### `GET /v1/entities`
Without `type`: the **taxonomy** (each entity_type + count) for category discovery.
With `?type=<t>`: entities of that type (same filters/paging as `/v1/places`).

---

## The two signals

**Trust** (corroboration) — how well **source-corroborated**, i.e. source coverage, not
independently-verified truth (time-independent): `0.70·breadth` (distinct sources, caps at 4)
+ `0.30·diversity` (distinct platforms). Exposed as `trust: {sources, platforms,
latest_source, score}`; `sort=trust` orders by this same score. See DECISIONS ADR-007.

**Freshness** (recency) — the recency of the most recent source (time-dependent), **only for
things that change**: `null`
for enduring types (art forms, festivals, sports…); for physical places it decays with
the newest source's age — fast for volatile categories (restaurants/hotels), slow for
semi-stable (monuments/parks). Exposed as `freshness: {latest_source, age_days, score,
label}`. See DECISIONS ADR-008.

They're **orthogonal**: a place can be high-trust **and** stale.

---

## Deploy

Containerized with a multi-stage build → distroless static image (nonroot, ~tiny):

```bash
docker build -t rasta-api .
docker run -p 8080:8080 -e DATABASE_URL="<supabase session-pooler url>" rasta-api
```

The app binds `:$PORT` (default 8080), so Render / Railway / Fly inject `PORT` for you —
set `DATABASE_URL` (and later `REDIS_URL`, `RAZORPAY_*`) in the platform's env. `.env` is
gitignored and `.dockerignore`d, so secrets never enter the image.

## Docs

- [`POSITIONING.md`](./POSITIONING.md) — the north star: what this is, why it's not
  generic, the roadmap.
- [`DECISIONS.md`](./DECISIONS.md) — the running ADR log (why Go/chi/pgx, the envelope,
  trust, freshness, geo + search, …).

## Status

- **M1 (public read)** ✅ — endpoints + trust + freshness + geo/fuzzy search + keyset
  pagination + OpenAPI/Swagger UI + Docker, deployed on Render.
- **M2 (scalable layer)** ✅ — API-key auth → plans, Redis rate limiting + anti-scraping,
  response caching (ETag/304), unit tests + GitHub Actions CI.
- **M3 (developer portal)** ✅ — Supabase-Auth signup/login, dashboard to create/revoke
  keys and watch per-key usage, API reference rendered from the OpenAPI spec (Scalar). The
  portal is the Next.js app in the Rasta repo's `web/` (deployed on Vercel), which also
  hosts the live landing page + interactive explorer that dogfoods this API.
- **M4 (Razorpay paywall)** ✅ — Free/Pro/Enterprise plans, subscription checkout + webhook
  that flips a key's plan (the Go API reads the plan fresh per request, so no API change was
  needed). Functionality is complete; live Razorpay keys are added in the portal env to go live.
- **Next:** M5 (consumer site that browses the graph) · M6 (polish, custom domains, SDK).
