# Rasta API — v1 decisions log

A running, plain-English record of **why** this service is built the way it is.
It's a teaching document as much as a reference: each entry states the decision,
the alternatives we weighed, and why we picked what we picked. Newest at the top
of each milestone.

Format per entry: **Decision → Alternatives → Why → Revisit when**.

---

## M4 — paywall (in progress)

### ADR-021 · The paywall needs ZERO API changes — plan is read fresh per request
- **Decision:** billing (Razorpay subscriptions) lives entirely in the Next app + DB. This service
  is untouched: it already resolves a key → plan by reading `api_keys.plan` on **every** request
  (no plan cache). So granting Pro is just the control plane stamping `plan='pro'` on the user's
  keys; the next request here enforces it.
- **Alternatives:** a plan/entitlements cache in Redis (would need busting on every billing event);
  the API calling a billing service to resolve entitlements (couples the hot path to billing uptime);
  a `users.plan` join on each auth lookup (extra query; the `plan` column already denormalizes it).
- **Why:** reading the column per-request is cheap (indexed hash lookup already happens for auth) and
  makes plan changes instantaneous without any cross-service coordination or cache invalidation. The
  data plane stays a pure read path; billing is a write the control plane owns (cf. ADR-018).
- **Revisit when:** per-request DB load becomes a concern → cache key→plan in Redis with a short TTL
  and bust it from the webhook; or entitlements grow beyond a single `plan` string.

## M3 — developer portal (in progress)

> The portal lives in the `web/` repo (Next.js). Deep write-up:
> [`../ts/web/ARCHITECTURE.md`](../ts/web/ARCHITECTURE.md). These two ADRs are here because they
> constrain **this** service.

### ADR-020 · One developer portal (on the web app); docs render from the live spec
- **Decision:** the whole developer surface — landing, **docs**, signup/login, dashboard — lives
  under `/developers/*` on the Next app. The docs page renders **this service's live OpenAPI spec**
  (`/swagger/doc.json`) with Scalar. This API keeps serving its own `/swagger/` UI as the raw/backup
  view, and its CORS stays `*` so the portal (another origin) can fetch the spec and run "try it".
- **Alternatives:** hand-written docs in the web app (drift from the API); send developers to the
  API's `/swagger/` for docs but the web app for signup (the split that prompted this — two domains,
  no shared front door); serve the whole portal from Go (accounts/sessions/HTML don't belong in the
  read-only data plane).
- **Why:** the API's annotations are the single source of truth; rendering that same spec in the
  portal means docs can't go stale, while the developer gets one coherent place to read, sign up,
  get a key, and try calls. The spec is authored here (swaggo) precisely so the portal can consume
  it without duplication.
- **Revisit when:** we want versioned/multi-spec docs or offline docs → snapshot the spec at build
  and serve a pinned copy per API version.

### ADR-019 · Per-key usage counted by the API (fire-and-forget daily upsert)
- **Decision:** on every authenticated request the API bumps a per-key **daily** counter
  in `api_usage(api_key_id, day, requests)` — an upsert on the unique `(api_key_id, day)` —
  **and** stamps `last_used_at`, both in one round-trip via a data-modifying CTE
  (`RecordKeyUsage`). It runs in a goroutine, errors ignored, so it's off the request's
  latency path and never fails a request. The day bucket is explicit **UTC**
  (`(now() at time zone 'utc')::date`) so it matches the dashboard's day math. The portal
  reads this table directly (scoped to the dev's key ids) — no usage endpoint on the API.
- **Alternatives:** per-request row (an event log) — accurate but unbounded and needs
  roll-ups; Redis counters flushed nightly — fast but a flush gap loses data and adds a job;
  a `GET /v1/usage` endpoint — more API surface for data the portal can read straight from PG.
- **Why:** one row per key per day is tiny, durable, and already the shape the dashboard
  wants (totals + a sparkline). Fire-and-forget keeps the hot path fast; a lost increment
  under load is acceptable for a usage meter (it's not billing-grade — that tightens in M4).
  Daily granularity, not per-minute, because the view shows trends, and the rate-limiter
  already owns burst control in Redis.
- **Revisit when:** billing needs exact counts (M4) → either make the write non-fire-and-forget
  on metered plans, or reconcile against Razorpay; or we want hourly granularity → add an
  `hour` bucket or a short-retention event table rolled up nightly.

### ADR-018 · Key issuance lives in the Next app; the Go API only reads keys
- **Decision:** developers self-issue/revoke keys from the portal (Next Server Actions, using the
  `service_role` Postgres client). This Go service **never writes** `api_keys` — it only reads a
  key → plan. The `mintkey` CLI stays as a dev/ops tool.
- **Alternatives:** a `POST /v1/keys` endpoint on the Go API; issuing from a separate admin service.
- **Why:** issuance is an *account mutation*; serving is *read-only*. Splitting them means the
  always-on data plane holds **no write credential** for the key table and can't be coerced into
  minting keys, while the one privileged credential (`service_role`) lives in the one app that
  already owns accounts + sessions. Fewer endpoints to secure on the hot path.
- **Revisit when:** we want programmatic key provisioning (e.g. an enterprise onboarding API) —
  then add a narrowly-scoped, separately-authed endpoint, still not on the public `/v1` surface.

### ADR-017 · The key format is a cross-language contract (TS mints, Go validates)
- **Decision:** the portal (`web/lib/apikey.ts`, Web Crypto) and this service
  (`internal/auth`, `crypto/sha256`) implement the **same** format independently — no shared lib:
  `raw = "khoj_" + 24 random bytes hex`; store only `sha256(raw)` hex; `prefix = raw[:14]`.
- **Alternatives:** a shared package (impossible across Go/TS); the Go API issuing keys (see ADR-018);
  a JWT/asymmetric scheme.
- **Why:** an opaque random token checked by hash is the simplest thing that is also safe — only the
  hash is stored, so a DB leak can't be replayed, and the raw key is unrecoverable (hence the
  one-time reveal). Two tiny implementations agreeing on a byte format is cheaper than any shared
  build. **Verified end-to-end:** a TS-minted key authenticates here as its plan; revoke → 401.
- **Revisit when:** keys need embedded claims or rotation without a DB hit — move to signed tokens
  (and then the signing key *is* shared state to manage).

---

## M2 — scalable layer (complete)

### ADR-016 · Unit tests for the core logic + GitHub Actions CI
- **Decision:** white-box unit tests for the pure business logic — trust scoring (saturation,
  diversity), freshness (enduring→nil, volatile decay, labels), cursor round-trip, key
  hashing, header key-extraction, plan resolution, ETag — plus a GitHub Actions workflow
  (`build` → `vet` → `test`) on every push/PR. **No DB in CI.**
- **Why:** those functions hold the actual decisions; testing them is the high-value, fast,
  deterministic coverage, and it runs anywhere with no secrets — so the CI badge stays green
  without a database. Handler/integration tests need a throwaway Postgres (service container +
  migrations); deferred rather than block CI on infra.
- **Revisit when:** we want end-to-end handler tests — add a Postgres service to the workflow,
  run migrations, and seed a tiny fixture.

### ADR-015 · Response caching (Redis) + ETag / 304
- **Decision:** a GET cache middleware (after auth + rate limit) stores each 200 JSON body in
  Redis for 60s and serves repeats from there (`X-Cache: HIT`), skipping the DB. It sets a
  strong **ETag** and honours **If-None-Match → 304**. The cache key includes the caller's
  plan (page caps differ by tier). Fails open (no Redis / error → just runs the handler).
- **Why:** hot queries (the same city/places page) stop hitting Postgres — less cost, lower
  latency — and 304s save bandwidth for polling clients. A 60s TTL is safe because the graph
  only changes on a batch run; short enough that a new batch shows up within a minute.
- **Alternatives:** in-memory cache (per-instance, lost on restart, useless across Render
  scale-out); a CDN (overkill for JSON with per-plan variance); long TTL + explicit
  invalidation (more moving parts than M2 needs — revisit below).
- **Revisit when:** we bust the cache on ingest (push-invalidate) instead of relying on TTL,
  or add stale-while-revalidate.

### ADR-014 · Plan-aware rate limiting + anti-scraping (Redis fixed windows)
- **Decision:** a middleware on `/v1` (after auth) enforces two fixed windows per caller —
  per-minute (burst) and per-day (quota) — in **one atomic Lua `EVAL`** on Upstash Redis
  (REST), i.e. one round-trip per request. Over budget → `429 rate_limited` +
  `RateLimit-Limit/Remaining/Reset` + `Retry-After`. Keyed by API-key id, or **client IP
  for anonymous**. **Anti-scrape** is three layers: plan-sized limits, a **tight anonymous
  daily budget (200/day)**, and a **plan-aware max page size** (anonymous `limit` capped at
  25) — so pulling the ~5k-entity graph without a key isn't feasible in a day.
- **Why:** this is the cost/abuse cap. Fixed windows in one Lua call keep it to a single
  HTTP round-trip (Upstash REST latency matters); limits compared in Go so one script fits
  all plans. The limiter **fails open** (Redis error/unconfigured → allow) — a Redis hiccup
  degrades protection rather than taking the API down; it's also a no-op locally without
  creds. Scraping defense leans on making *volume* require a key (attributable, revocable).
- **Alternatives:** in-memory limiter (doesn't survive restarts or multiple instances);
  sliding-window log (more accurate, but multiple Redis ops/round-trips); token bucket
  (fine, similar). Fixed window is the simplest thing that's correct enough and cheap.
- **Caveats:** (1) IP-based anonymous limiting behind a proxy can be evaded by spoofing
  `X-Forwarded-For` — the robust answer is "require a key for volume" (tiers enable it) and
  trusting the platform's client-IP header; the daily budget still deters casual scraping.
  (2) `RateLimit-Reset` is the window length, not the exact TTL. (3) Shares the hackathon's
  Upstash instance, isolated by a `khoj:rl:` key prefix — a dedicated instance later.
- **Revisit when:** we add caching (Inc 3, cuts DB hits further), feature-gate full evidence
  to Pro, move to a dedicated Upstash, or want sliding-window accuracy.


### ADR-013 · API-key auth → plan, with a keyless public tier
- **Decision:** an auth middleware on `/v1` resolves the caller's **plan** from their key
  (`X-API-Key` or `Authorization: Bearer`), attaches it to the request context, and echoes
  `X-Plan`. **No key → `anonymous`** (a real tier with low limits), so the live demo keeps
  working; a **present-but-invalid/revoked key → 401**. Keys are stored as **sha256 hashes
  only** (raw key shown once by the `mintkey` tool). Plans (`anonymous/free/pro/enterprise`)
  and their limits live in code; the DB only records which plan a key is on.
- **Why:** the plan is the thing every scalable concern hangs off (rate limits, feature
  gates, usage) — resolving it once in middleware keeps handlers unaware of tiers. Hashing
  means a DB leak can't call the API. A keyless tier (vs mandatory keys) preserves the
  public demo while still exercising the whole plan machinery. Limits-in-code are one
  reviewable place; plan-on-key is a stopgap until M3 moves it to the user/subscription.
- **Alternatives:** mandatory keys (breaks the public demo); JWTs (no revocation without a
  blocklist — opaque keys + a hash lookup revoke instantly); plan in a config service
  (overkill now).
- **Revisit at M3/M4:** move the plan to the user/subscription (keys inherit), add scopes,
  and issue keys from the portal instead of `mintkey`.

## M1 — public read API (complete)

### ADR-012 · Container: multi-stage build → distroless static, nonroot
- **Decision:** a two-stage Dockerfile — build a fully static binary (`CGO_ENABLED=0`,
  `-trimpath -ldflags="-s -w"`) on `golang:1.27-alpine`, then run it on
  `gcr.io/distroless/static-debian12:nonroot`. `.dockerignore` excludes `.env`, `.git`,
  logs. The app binds `:$PORT` (default 8080), so Render/most PaaS inject `PORT`.
- **Why:** pgx is pure Go, so no libc is needed — distroless static is ~2 MB, has no shell
  or package manager (tiny attack surface), ships CA certs (for the TLS to Supabase), and
  runs as nonroot. Deps are cached in their own layer. Keeping `.env` out of the image is
  the one thing that must not be missed.
- **Revisit when:** we add CGO deps (then switch base), or need a healthcheck/OTel sidecar.

### ADR-011 · Keyset (cursor) pagination for the default ordering
- **Decision:** `/v1/places` (and `/v1/entities?type=`) return `meta.next_cursor`; passing
  it as `?cursor=` fetches the next page. The cursor is an opaque base64 of the last row's
  `(score, id)`; the next page is `where (coalesce(score,0), poi.id) < (cursorScore,
  cursorId)`. `offset` is still accepted (and used for the non-default sorts).
- **Why:** offset pagination re-scans and skips N rows (slow at depth) and can skip or
  duplicate rows when the data changes between pages. Keyset seeks directly to the cursor
  position — stable and fast regardless of depth. The default ordering already ends in a
  unique tiebreaker (`poi.id`), which is exactly what keyset needs.
- **Scope/caveat:** keyset needs a stable single ordering, so it's offered **only for the
  default sort**. `sort=trust|freshness`, `near=` (distance) and `q=` (similarity) keep
  `offset` and emit no cursor — their multi-key / computed orderings have no clean keyset,
  and they're "first page matters most" explore modes anyway. To make the tuple comparison
  valid the tiebreaker is `poi.id DESC` (both keys descending).
- **Revisit when:** we want cursors for the other sorts (encode the full ordering tuple), or
  bidirectional (prev) paging.


### ADR-010 · OpenAPI via swaggo, Swagger UI self-hosted; handlers as methods
- **Decision:** generate the OpenAPI spec from `// @...` annotations with `swag`, serve
  **Swagger UI from our own binary** at `/swagger/`, and **commit** the generated `docs/`.
  To make the annotations attachable, the inline route closures were refactored into
  methods on a small `api` struct (`a.listPlaces`, …) registered on the router.
- **Why:** free and fully self-hosted — no SaaS, no account, nothing phones home (the only
  paid "Swagger" is SmartBear's SwaggerHub, which we don't use). Docs live next to the code
  as annotations, so they drift less; the UI gives an interactive "try it out". swag emits
  OpenAPI 2.0, the pragmatic Go default. Committing `docs/` means the deploy image needs no
  `swag` CLI. The handler refactor is also just cleaner (shared deps on one struct) and sets
  up a future handlers package.
- **Alternatives:** hand-write the spec (drifts from code); OpenAPI 3 via `swaggest/rest`
  (more moving parts than M1 needs); SwaggerHub (paid SaaS — rejected).
- **Gotcha:** the `swag` CLI and the `swaggo/swag` library must be the same major version,
  or the generated `docs.go` references Spec fields the library lacks — pin both (v1.16.x).
- **Revisit when:** we want OpenAPI 3.x, or typed response schemas per endpoint (right now
  success bodies are documented as the shared `httpx.Envelope`).


### ADR-009 · Geo (radius + bbox) and fuzzy trigram search (Feature B)
- **Decision:** `/v1/places` gains `near=lat,lng` (+ optional `radius_km`) radius search
  with a computed `distance_km` and nearest-first sort; `bbox=minLng,minLat,maxLng,maxLat`
  map-viewport filter; and `q=` upgraded from `ILIKE` substring to **pg_trgm** fuzzy
  (typo-tolerant) + ranked by `similarity()`.
- **Why:** turns a filterable catalog into a location service (near-me) and a map backend
  (viewport), and makes search feel like search (ranked, typo-tolerant). Combined with
  trust/freshness it expresses queries stock travel APIs can't ("best-sourced, fresh
  restaurants within 2 km, nearest first"), and it shows real Postgres depth.
- **Alternatives:** PostGIS (overkill — the schema is plain lat/lng floats; haversine in
  SQL is exact and dependency-free at this scale); a search engine (Elasticsearch/Meili)
  for `q=` (overkill for name search — pg_trgm + a GIN index is fast and keeps one store).
- **Implementation:** haversine computed in SQL (least/greatest guard acos's domain);
  `distance_km` selected as an expression (NULL unless `near`); trigram via
  `create extension pg_trgm` + a GIN index on `name` (migration `20261109120000_*` in the
  pipeline repo). `q` is hybrid: `ILIKE OR name % q`, ordered by `similarity` when searching.
- **Caveat:** radius/bbox only cover geocoded entities; results are only as good as the
  coordinates — a few mis-geocoded POIs surface in the wrong place, so a geocoding-accuracy
  pass (validate a POI's coords against its destination's region) is a worthwhile follow-up.
- **Revisit when:** geocoding accuracy is cleaned up; or scale warrants PostGIS (KNN
  `<->` index) or a dedicated search service.


### ADR-008 · Freshness is a SEPARATE, type-gated axis (not part of trust)
- **Decision:** add a `freshness` object `{latest_source, age_days, score, label}`,
  distinct from `trust`. It's `null` for **enduring** types (art_form, performing_art,
  craft, festival, cuisine, dish, sport, cultural — they can't go stale). For physical
  places it decays with the newest source's age, **fast** for volatile categories
  (restaurant/cafe/hotel/shop/…, ~full<6mo → stale~22mo) and **slowly** for semi-stable
  ones (monument/museum/park, ~full<2y → stale~7y). Filters: `max_source_age_days=`
  (explicit) and `fresh_only=true` (band-aware "not stale"); plus `sort=freshness`.
- **Why:** this is the answer to "food places / hotels have a recency factor, so how do
  trust and recency co-exist?" (ADR-007 removed recency from trust). The two are
  orthogonal questions — *how well-corroborated* (trust, timeless) vs *how current*
  (freshness, only where the real thing changes). Gating freshness by type means (a)
  timeless cultural entities are never penalized, and (b) the re-scraping treadmill
  shrinks to just the volatile subset, which is exactly the set that *should* be
  refreshed. A place can be high-trust **and** stale (a once-great restaurant from
  2016) — only two separate axes can say that.
- **Alternatives:** fold recency back into one score (rejected — ADR-007); a single flat
  `max_age` filter for all types (rejected — would wrongly drop enduring entities and
  couldn't match per-band stale cutoffs).
- **Implementation:** computed on read from the same `latest` date the trust lateral
  already fetches (no migration, near-zero cost); band logic + stale cutoffs live in one
  place (`computeFreshness` + the `*StaleDays` consts the `fresh_only` SQL mirrors).
- **Revisit when:** we want a source-type half-life (a Wikipedia citation stays current
  longer than a one-off vlog), or precomputed columns if the lateral gets hot.


### ADR-007 · Trust/corroboration is a computed, first-class signal (Feature A — the headline)
- **Decision:** every place carries a `trust` object — `{sources, platforms, latest_source,
  score}` — where `score` (0..1) weights **breadth** (distinct sources, 0.70) and
  **diversity** (distinct *platforms*, 0.30). List endpoints gain `min_platforms=`
  (cross-platform corroboration) and `sort=trust`.
- **Recency is deliberately NOT in the score** (revised): source-age measures when *we*
  last ingested, not whether the entity is current. A centuries-old art form (Kathakali)
  isn't less trustworthy because our newest source is from 2021 — penalizing that would
  punish enduring/cultural entities for our ingestion gaps and force a perpetual
  re-scraping treadmill. `latest_source` is still exposed as plain info (doesn't move the
  score). A separate, type-aware *freshness* signal for volatile places (restaurants that
  may have closed) can come later.
- **Alternatives:** (a) just expose the raw source count (already there as `sources`);
  (b) precompute a trust column in the pipeline/DB; (c) fold trust into the existing
  `recommendation_score`.
- **Why:** provenance *is* the product's differentiator, so "how well-sourced is this?"
  deserves to be a filterable, sortable, visible number — distinct from `score` ("how
  good is the place"). Raw count alone misses that 3 *different platforms* corroborating
  is far stronger than 3 of the same; the diversity term captures that. We compute it
  **on read** via a lateral over the evidence (not a stored column) so M1 needs no
  migration and the number is always in sync with the evidence; the weights live in
  one Go function (`computeTrust`) so they're testable and tunable in one place.
- **Caveat:** `sort=trust` orders by platforms-then-sources in SQL (can't ORDER BY a
  Go-computed value); the `score` additionally decays by recency, so an old many-source
  entity can sort above a newer one with a higher score. Acceptable for v1.
- **Revisit when:** the lateral gets hot at scale → precompute `trust_*` columns during
  scoring and ORDER BY the stored score (then sort and score agree exactly).


### ADR-006 · `/v1/places/{slug}` returns the place *with* its evidence inline
- **Decision:** one request to `/v1/places/{slug}` returns the place object plus an
  `evidence[]` array — each entry is a source (platform, title, url, creator, date),
  a `stance`, strength/confidence, and the raw `claims`.
- **Alternatives:** (a) a separate `/v1/places/{slug}/evidence` endpoint; (b) return
  only IDs and make the client fetch each source.
- **Why:** the evidence *is* the product ("every place cites its sources"). A place
  without its receipts is the boring half of the data. One round-trip is what a
  consumer page or an LLM actually wants. We can still add a paginated
  `/evidence` sub-resource later if a place ever has hundreds of sources — today the
  max is small, so inlining wins. The heavy, per-plan "full evidence" gating lands
  in M2, not here.
- **Revisit when:** a single place exceeds ~50 evidence rows, or Pro-tier evidence
  gating needs its own cursor.

### ADR-005 · `claims` is passed through as raw JSON, not re-typed in Go
- **Decision:** `Evidence.Claims` is `json.RawMessage` — pgx scans the `jsonb`
  column and we hand it to the client verbatim.
- **Alternatives:** define a `Claim` struct (`field, value, evidence, confidence,
  timestamp_seconds`) and decode into it.
- **Why:** the extractor (an LLM) occasionally adds fields; a rigid struct would
  silently drop them, and the API would quietly lie about what a source said. Raw
  pass-through is lossless and one less place to keep in sync with the pipeline. The
  cost — no compile-time guarantee on claim shape — is acceptable for a read API
  whose claims originate from our own trusted pipeline.
- **Revisit when:** we need to filter/sort *by* a claim field in SQL (then we'd
  promote the hot fields to typed columns or a GIN index), or we expose a
  claims-only endpoint.

### ADR-004 · Nullable columns are pointers (`*string`, `*float64`), serialized as JSON `null`
- **Decision:** `Category`, `Lat`, `Lng`, `Title`, `Creator`, `UploadDate`, etc. are
  pointer fields.
- **Alternatives:** `sql.NullString`/`pgtype.Text` (serialize to `{"String":"","Valid":false}`
  unless customized); or non-pointer zero values (`""`, `0`).
- **Why:** a cultural entity genuinely *has no* category and an un-geocoded place
  *has no* lat/lng — that's semantically `null`, not `0` or `""` (0,0 is a real point
  in the ocean). Pointers give clean `null` in JSON with no wrapper struct. The
  tradeoff is nil-checks in Go code, which is a fair price for an honest contract.
- **Revisit when:** never, probably — this is the idiomatic Go/pgx answer.

### ADR-003 · Dynamic filters are built as **parameterized** SQL, never string-concatenated values
- **Decision:** `ListPlaces` builds its `WHERE` from whichever filters are set, but
  every value goes through pgx as a positional parameter (`$1, $2, …`). An `add()`
  closure appends the arg and records the condition referencing it by position.
- **Alternatives:** a query builder library (squirrel); or formatting values into the
  SQL string.
- **Why:** value-concatenation is the classic SQL-injection hole; parameterization
  makes injection impossible *by construction*, and the DB can also cache the plan.
  A builder lib is more than six optional filters justify. Only the *structure*
  (which conditions exist) is built with `fmt`, never the data.
- **Revisit when:** the filter surface grows past what hand-building stays readable
  for — then adopt sqlc (see ADR-002) or a builder.

### ADR-002 · M1 hand-writes SQL with pgx; sqlc comes in a later milestone
- **Decision:** queries are hand-written Go strings against `pgxpool` for now.
- **Alternatives:** sqlc (type-safe codegen from `.sql` files) now; or a full ORM
  (GORM, ent).
- **Why:** we're learning the stack and the query surface is tiny (stats, places,
  place-detail). Hand-written pgx keeps the whole request path visible with zero
  codegen or ORM magic to reason about — best for understanding *and* for control
  over the exact SQL. sqlc earns its keep once the read surface is large and we want
  compile-time guarantees across many queries; an ORM hides the SQL, which is the
  opposite of what a learning build wants.
- **Revisit when:** the query count grows (M2+) or we want typed query signatures —
  switch to sqlc then.

### ADR-001 · One JSON envelope for every response: `{data, meta}` / `{error:{code,message}}`
- **Decision:** success is `{"data": …, "meta": …}`; failure is
  `{"error": {"code", "message"}}` with a machine-readable `code`.
- **Alternatives:** return bare arrays/objects; or model errors as HTTP status only.
- **Why:** one predictable shape across the whole API means clients write one parser
  and one error handler. `meta` carries paging/counts without polluting `data`. The
  stable `code` lets clients branch on errors without string-matching messages (which
  we're free to reword). This is the contract everything else hangs off.
- **Revisit when:** we add cursor pagination (M1 tail) — `meta` gains a `next_cursor`
  but the envelope shape doesn't change.

---

## M0 — platform choices (decided at kickoff)

### Why Go for this service
- **Decision:** the public API is a standalone Go service (new `rasta-api` repo).
- **Alternatives considered:** keep it in the existing Python pipeline (FastAPI);
  a Node/TypeScript service alongside `web/`.
- **Why:** the pipeline (Python) and the serving layer have opposite shapes — the
  pipeline is batch, LLM-bound, run-when-we-say; the API is long-lived, concurrent,
  latency-sensitive, and will fan out to Redis + Postgres per request. Go's
  goroutines + a real connection pool (`pgxpool`) handle many concurrent short
  requests with a tiny memory footprint, it compiles to one static binary (trivial
  container, fast cold start on Render), and its explicit error handling suits an
  always-on service. Keeping it a *separate repo* also makes it a clean portfolio
  artifact and keeps serving concerns out of the data pipeline. Python/FastAPI would
  work but shares a GIL and a heavier deploy; Node would mean a third language with
  weaker CPU-bound and concurrency ergonomics than Go.
- **Revisit when:** never for v1 — this is a foundational bet we're deliberately making.

### `chi` router · `pgx`/`pgxpool` driver · `godotenv` config
- **Decision:** `chi` for routing/middleware, `pgx` (+ `pgxpool`) straight to Postgres,
  `godotenv` for local env.
- **Alternatives:** stdlib `net/http` mux (pre-1.22 pattern limits); Gin/Echo
  (batteries-included frameworks); `database/sql` + `lib/pq`.
- **Why:** `chi` is a thin layer *over* stdlib `net/http` — idiomatic handlers, a
  composable middleware chain, URL params — without a framework's conventions to
  learn or fight. `pgx` is the fastest, most Postgres-native Go driver (binary
  protocol, real `jsonb`/array/`uuid` support, a pool that matches the Supabase
  session-pooler rule of never holding a connection across other work). Gin/Echo
  would add surface area we don't need; `database/sql` would cost us pgx's
  Postgres-native types.
- **Revisit when:** not expected; these are the stack's load-bearing picks.

### Connection discipline: short queries over a pool, never held across work
- **Decision:** every store method runs a short query and returns; `pgxpool` owns the
  connections.
- **Why:** the Supabase **session pooler** drops idle connections — holding one across
  an LLM/network call (as the pipeline learned the hard way) breaks. Handlers stay
  short and the pool reconnects as needed. Use the IPv4 session-pooler URL, not the
  IPv6 direct endpoint.
- **Revisit when:** never — this is a hard constraint of the hosting.

### Audit P1 fixes — enforce the evidence gate, clamp trust, open CORS for keys (2026-11-22)
- **Decision:** (a) CORS now allows `X-API-Key` + `Authorization` so a browser app can
  call the API with its key; (b) `computeTrust` clamps to `[0,1]` and guards
  `platforms==0` (it could previously go negative); (c) the documented **`FullEvidence`**
  plan gate is now enforced in `GetPlace`'s handler as a **teaser**: anonymous/free callers
  get every source (the "receipts": platform/title/url/creator/stance) PLUS the extracted
  `claims` from the single top (best-corroborated) source; Pro/Enterprise get every source's
  claims. `meta.full_evidence` tells a caller which tier they got.
- **Why:** these were flagged by an external audit (see `AUDIT-REMEDIATION.md` in the data
  repo). The evidence gate was modeled + advertised but unenforced, so Pro's headline
  feature was free; the full claim set is also the most valuable structured data and the
  main bulk-scrape target. The **teaser** (top-source claims for free, all for Pro) was
  chosen over a hard claims cut so the public demo stays rich **without needing a key**,
  while "see every source's claims" is still a genuine Pro upsell.
- **Note:** the consumer demo site dogfoods the API anonymously and now looks good on the
  teaser alone. `web/lib/khoj.ts` can still send an **optional** `KHOJ_API_KEY` (a no-user
  key minted at `enterprise`, so billing never touches it) to show the full claim set.
- **Anti-abuse for anonymous:** handled by the existing per-IP rate limiter (anon = 30/min +
  200/day **per IP**, 429 over-limit), not by hard IP bans — see ADR on rate limiting.
- **Revisit when:** we want finer teaser control (e.g. N claims instead of 1 source) or a
  metered "N full places/day" free allowance.

## ADR: Input validation on read endpoints (audit 3.3 / 6.3) — 2026-11-28
- **Decision:** `/v1/places`, `/v1/cities`, `/v1/entities` now run `validateQuery` first and
  return `400 invalid_parameter` with a human-readable reason for malformed input, instead of
  silently ignoring it. Checks: `sort` against an allow-list (`trust|freshness`); `q` length
  capped (120); enum-ish filters (`city/country/category/type`) length-capped (60) + charset
  `[A-Za-z0-9 _-]` (covers "India", "port-blair", "street_food", "performing_art"); numeric
  filters (`min_sources/min_platforms/min_places`) bounded `[0,10000]`; `limit` must be ≥1;
  `offset` bounded `[0,100000]` (deeper paging uses the keyset cursor); `max_source_age_days`
  bounded. Covered by `cmd/api/validate_test.go`.
- **Why:** this is **defense-in-depth + abuse-prevention, not injection protection** — every
  value already reaches SQL as a bound `$N` parameter (`store.go`), so injection was already
  impossible. The gaps were UX/robustness: an unknown `?sort=` was silently dropped to the
  default (confusing), and an unbounded `q` / giant `offset` could force an expensive scan.
  Explicit 400s make the contract honest and cut off pathological queries.
- **Note:** `q`'s charset is deliberately NOT restricted (free-text search legitimately
  contains apostrophes, etc.); only its length is. `limit` is still additionally clamped to
  the caller's per-plan `MaxPageSize` after validation.
- **Revisit when:** we expose a write/search endpoint that needs stricter per-field schemas,
  or want the enum filters validated against the live DB taxonomy rather than a charset shape.

## ADR: /v1/stats counts only resolved sources (audit 7.1) — 2026-12-05
- **Decision:** the `sources` figure in `/v1/stats` (and the landing page) now counts only
  `sources` rows with `status = 'resolved'` — the ones whose extracted entities/claims are
  actually live in the graph — instead of `count(*)` over the whole table.
- **Why:** `count(*)` also swept in `failed` (e.g. a mid-run LLM-key expiry leaves transcribed
  episodes with no entities/claims), `gated` (rejected by the travel gate), and
  `transcript_fetched` (fetched, not yet extracted) rows, which back zero data. That inflated
  the public provenance number — the one metric the product's "every result cites its sources"
  pitch rests on. The honest headline is the number of sources whose evidence a caller can
  actually pull via `/v1/places/{slug}`.
- **Example:** at the time of the fix the table held 2,180 resolved + 87 failed + 2
  transcript_fetched + 1 gated = 2,270 rows; the endpoint reported 2,270 and now reports 2,180.
- **Scope:** this is the endpoint-honesty half of 7.1. The other half — generating a `STATS.md`
  from `scripts/report_stats.py` so hand-written doc counts stop drifting — is still open.
- **Revisit when:** we want to surface the pipeline funnel (fetched→extracted→resolved→failed)
  as its own diagnostic endpoint, which would report the other statuses deliberately, not by
  accident.

## ADR: one-time (non-recurring) Pro grants expire via plan_expires_at — 2026-12-06
- **Decision:** `api_keys` gains a nullable `plan_expires_at`. The auth middleware, which
  already resolves the plan from the DB on every request, treats a key whose
  `plan_expires_at` is in the past as **Free** (`internal/auth` + `internal/store/keys.go`).
- **Why:** the web portal now offers a *true one-time* Pro purchase (a single Razorpay
  Order, any card, no e-mandate) alongside the recurring subscription. A one-time grant
  must lapse after a fixed window. Because the Go API reads the plan per-request, a single
  expiry check there reverts the key the instant it lapses — **no cron, no scheduled job,
  no sweeper** to run or monitor. Recurring subscriptions leave `plan_expires_at` NULL
  (their lifetime is governed by `subscription.*` webhook events, not a date).
- **Enforcement point:** the Go API is the single source of truth for what's enforced, so
  the check lives here, not in the web layer. The web portal computes the *effective* plan
  (subscription OR unexpired one-time payment) only for display + for stamping new keys.
- **Revisit when:** we want a grace period, proration, or to notify before expiry — all of
  which would read the same column, so the data model already supports them.

## ADR: observability — structured JSON logs + /metrics, no external APM — 2026-12-14
- **Decision:** replace chi's human-text `middleware.Logger` with `internal/obs.Logger`,
  which emits one structured JSON line per request (`request_id`, `method`, `path`,
  `status`, `bytes`, `duration_ms`, `ip`, `plan`, `ua`), echoes `X-Request-Id`, and feeds
  an in-process latency recorder exposed at `GET /metrics` (count, p50/p95/p99, status
  classes). Request IDs come from the existing `middleware.RequestID`; `plan` is read from
  the `X-Plan` header the auth middleware already sets. Resolves audit 3.6.
- **Why:** the API ran on chi's text logger — unparseable, no latency percentiles, no way
  to answer "what's our p95?" without a log pipeline. JSON-to-stdout is what Render and most
  log shippers ingest for free, and an always-on `/metrics` snapshot gives p95 without
  standing up Prometheus. The recorder is a fixed-size ring (4096 samples) + cumulative
  counters, so it is O(window·log) per scrape and allocation-free per request — no memory
  growth, no scrape endpoint to secure (it exposes timing, never data).
- **Scope:** per-request access logging + latency. Lifecycle logs (startup/shutdown) stay on
  std `log`. Covered by `internal/obs/obs_test.go` (percentiles, window bound, header echo).
- **Revisit when:** we want per-route breakdowns, histograms in Prometheus text format, or
  trace propagation — all of which can extend `Metrics`/`Logger` without changing callers.

## ADR: graph-wide site views read build-time snapshots — 2026-12-22
- **Decision:** the consumer site's two *graph-wide* views — the India density map
  (`/map`, homepage "Atlas") and the provenance charts (`/provenance`) — read static JSON
  snapshots written by the pipeline at consolidation time (`scripts/export_map_points.py` →
  `web/public/data/poi-points.json`; `scripts/export_provenance.py` →
  `web/data/provenance.json`), not the API. Every *per-entity* page still fetches live from
  the API. Both snapshots carry `generated_at` and are refreshed after every data wave.
- **Why:** these views need the whole graph at once. `/v1/places` hard-caps at 100 rows/page,
  so the map would cost 120+ requests per view (and grows with every wave); `/v1/stats`
  exposes four totals, not the breakdowns the charts need. Adding bulk/aggregate endpoints
  would widen the public API surface (and its rate-limit and caching story) for what are
  summaries of data that only changes when a wave lands.
- **Cost:** the site no longer dogfoods the API for these two views, and a snapshot can lag
  the live graph between waves (shown on the page via `generated_at`).
- **Revisit when:** customers ask for aggregate stats or bulk geo export — then promote the
  same queries to API endpoints (e.g. `/v1/stats/provenance`, a tiled `/v1/geo`) and point the
  site at them.
- **Addendum (2026-12-22):** the `/map` state choropleth follows the same pattern
  (`scripts/export_state_coverage.py` → `web/data/state-coverage.json`). States are derived by
  point-in-polygon against DataMeet's CC BY 4.0 polygons because the graph stores no state;
  if a state/region field is ever added to destinations, compute this from it instead.

## ADR: "in India" means the official boundary, and the graph stays inside it — 2026-12-24
- **Decision:** the graph covers India as drawn on the Government of India's official map.
  - **Geocoders:** both the POI and destination geocoders reject any hit outside DataMeet's state
    polygons, with a ~16 km offshore margin (~33 km on coasts with no foreign territory in
    reach). This replaces a lat/lng rectangle.
  - **Disputed areas:** J&K and Ladakh include PoK, Gilgit-Baltistan, Aksai Chin and Shaksgam.
    Places there are kept and located. When a search is already bounded by its destination,
    Nominatim's `countrycodes=in` is dropped, because OSM files those areas under Pakistan and
    China.
  - **Foreign places:** places in neighbouring countries are deactivated, not deleted
    (`scripts/deactivate_foreign.py`, which records a reason in `attributes`).
- **Why:**
  - The rectangle held Lahore, Sylhet, Kathmandu, Bhutan and western Tibet. Same-name hits there
    passed, and foreign destinations were anchored to same-name spots in India, so their places
    showed up on the India map in the wrong state.
  - A product about India's places has to use one boundary consistently, and the official one
    is the boundary an Indian product is expected to show.
- **Cost:**
  - Point-in-polygon on every geocoder hit is pure Python but fast enough at our rate limits.
  - The foreign-destination list is curated by hand and must be extended after each wave's dry
    run.
  - Tiny islets more than 16–33 km from the drawn coast are still rejected.
- **Revisit when:** destinations get a country/state field at resolve time. Then reject
  foreign places before they are created, instead of cleaning up afterwards.
