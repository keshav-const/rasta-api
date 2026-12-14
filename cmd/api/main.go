// Command api is the Rasta API HTTP service.
//
// Wiring: load config -> open a pgx pool to Supabase -> build the chi router with
// the middleware chain -> serve with graceful shutdown.
//
// @title           Khoj API
// @version         1.0
// @description     A **provenance-first cultural data API for India** — thousands of source-attributed places and living traditions where every claim cites the independent sources behind it.
// @description
// @description     ## Authentication
// @description     Send your key as the `X-API-Key` header. You can also call the API **without a key** (anonymous tier) to try it — anonymous requests are tightly rate-limited. Get a key at the developer portal.
// @description     ```
// @description     curl -H "X-API-Key: khoj_…" https://khoj-ibli.onrender.com/v1/places?city=jaipur
// @description     ```
// @description
// @description     ## Plans & rate limits
// @description     Every response carries `RateLimit-Limit`, `RateLimit-Remaining` and `RateLimit-Reset` headers; over-limit requests get `429`.
// @description     | Plan | req/min | req/day | max page | full evidence |
// @description     |------|--------:|--------:|---------:|:--:|
// @description     | anonymous | 30 | 200 | 25 | — |
// @description     | free | 60 | 5,000 | 100 | — |
// @description     | pro | 600 | 100,000 | 100 | ✓ |
// @description
// @description     ## Corroboration & recency — the two signals that make Khoj different
// @description     Each entity carries a **`trust`** object — a **corroboration** signal: how many distinct sources, across how many platforms, attribute the entity (score 0–1 from source breadth × platform diversity; it measures source coverage, not independently-verified truth) — and, where applicable, a **`freshness`** object: the recency of its most recent source (`fresh`/`aging`/`stale`, or `null` for enduring traditions — not a live re-check). Filter with `min_sources`, `min_platforms`, `fresh_only`; `sort=trust` orders by that same corroboration score, `sort=freshness` by most-recent-source date.
// @description
// @description     ## Pagination
// @description     Default ordering supports **keyset pagination**: pass the `next_cursor` from a response's `meta` back as `cursor=` for the next page.
// @BasePath        /
// (no @schemes — Swagger UI then uses the page's own protocol, so "Try it out"
//
//	calls https on Render and http locally, avoiding mixed-content failures.)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgxpool"
	httpSwagger "github.com/swaggo/http-swagger"

	"github.com/keshav-const/rasta-api/internal/auth"
	"github.com/keshav-const/rasta-api/internal/cache"
	"github.com/keshav-const/rasta-api/internal/config"
	"github.com/keshav-const/rasta-api/internal/httpx"
	"github.com/keshav-const/rasta-api/internal/kv"
	"github.com/keshav-const/rasta-api/internal/obs"
	"github.com/keshav-const/rasta-api/internal/ratelimit"
	"github.com/keshav-const/rasta-api/internal/store"

	_ "github.com/keshav-const/rasta-api/docs" // generated OpenAPI spec (swag init)
)

// api holds the shared dependencies every handler needs. Handlers are methods on
// it, so swaggo can attach @annotations to them (anonymous closures can't be).
type api struct {
	db   *store.Store
	pool *pgxpool.Pool
}

func main() {
	cfg := config.Load()
	if cfg.DatabaseURL == "" {
		log.Fatal("DATABASE_URL is not set")
	}

	// pgxpool manages a pool of short-lived connections and reconnects as needed —
	// exactly what the Supabase session pooler wants (never hold one across a call).
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("db pool: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("db ping: %v", err)
	}
	a := &api{db: store.New(pool), pool: pool}

	redis := kv.New(cfg.RedisRestURL, cfg.RedisRestToken)
	limiter := ratelimit.New(redis)
	if redis.Enabled() {
		log.Println("redis: enabled (rate limiting + response cache)")
	} else {
		log.Println("redis: DISABLED (set REDIS_REST_URL/REDIS_REST_TOKEN) — rate limit + cache off")
	}

	// The middleware chain every request flows through.
	metrics := obs.NewMetrics()
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	// Structured JSON access logs (request_id + status + latency) and the latency
	// recorder behind /metrics — replaces chi's human-text Logger (audit 3.6).
	r.Use(obs.Logger(metrics))
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(15 * time.Second))
	// CORS: this is a public read API, so allow any origin to GET it (from browsers,
	// the playground, other sites). Read-only, so no credentials/writes exposed.
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "OPTIONS"},
		// Allow the API-key headers through preflight, so a browser app can call the
		// API with its key (X-API-Key or Authorization: Bearer). Without these a keyed
		// cross-origin fetch fails CORS even though the server accepts the header.
		AllowedHeaders: []string{"Accept", "Content-Type", "X-API-Key", "Authorization"},
		MaxAge:         300,
	}))

	r.Get("/healthz", a.healthz)
	// Operational latency snapshot (count, p50/p95/p99, status-class breakdown).
	// Public + unauthenticated by design — it exposes no data, only service timing.
	r.Get("/metrics", metrics.MetricsHandler)
	// Interactive API docs (Swagger UI) served from our own binary — no external
	// service, reads the spec generated by `swag init` into ./docs.
	r.Get("/swagger/*", httpSwagger.Handler(httpSwagger.URL("/swagger/doc.json")))

	r.Route("/v1", func(r chi.Router) {
		// Resolve the caller's plan from their API key (anonymous if none). /healthz
		// and /swagger stay public and un-gated above.
		r.Use(auth.Middleware(a.db))
		// Then enforce the plan's rate limits (429 + RateLimit-* headers).
		r.Use(rateLimitMiddleware(limiter))
		// Then serve hot GETs from Redis + ETag/304 (60s TTL; data changes rarely).
		r.Use(cache.Middleware(redis, 60))
		r.Get("/stats", a.stats)
		r.Get("/places", a.listPlaces)
		r.Get("/places/{slug}", a.getPlace)
		r.Get("/cities", a.listCities)
		r.Get("/entities", a.listEntities)
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      r,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 20 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Serve in the background, then block until a shutdown signal.
	go func() {
		log.Printf("rasta-api listening on :%s (docs at /swagger/)", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// healthz godoc
// @Summary      Liveness & readiness
// @Description  Returns ok, and 503 if the database is unreachable.
// @Tags         system
// @Produce      json
// @Success      200 {object} httpx.Envelope
// @Failure      503 {object} httpx.Envelope
// @Router       /healthz [get]
func (a *api) healthz(w http.ResponseWriter, req *http.Request) {
	if err := a.pool.Ping(req.Context()); err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "db_unavailable", "database not reachable")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"}, nil)
}

// stats godoc
// @Summary      Headline graph counts
// @Description  Totals for places, cities, sources and claims.
// @Tags         system
// @Produce      json
// @Success      200 {object} httpx.Envelope
// @Router       /v1/stats [get]
func (a *api) stats(w http.ResponseWriter, req *http.Request) {
	st, err := a.db.Stats(req.Context())
	if err != nil {
		log.Printf("stats: %v", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "could not load stats")
		return
	}
	httpx.JSON(w, http.StatusOK, st, nil)
}

// listPlaces godoc
// @Summary      List & filter entities
// @Description  Ranked list of places and cultural entities. Each item carries a trust object and, where applicable, a freshness object. Supports geo (near/bbox) and fuzzy search.
// @Tags         places
// @Produce      json
// @Param        city          query string  false "destination slug (e.g. jaipur)"
// @Param        country       query string  false "e.g. India"
// @Param        category      query string  false "poi_category (e.g. temple, restaurant)"
// @Param        type          query string  false "entity_type (poi, festival, sport, cuisine, ...)"
// @Param        q             query string  false "fuzzy name search (typo-tolerant, ranked)"
// @Param        min_sources   query int     false "only entities backed by >= N distinct sources"
// @Param        min_platforms query int     false "only entities across >= N distinct platforms"
// @Param        max_source_age_days query int false "drop entities whose newest source is older (enduring types exempt)"
// @Param        fresh_only    query boolean false "drop entities whose freshness would be stale (band-aware)"
// @Param        near          query string  false "lat,lng for radius search"
// @Param        radius_km     query number  false "radius (km) for near="
// @Param        bbox          query string  false "minLng,minLat,maxLng,maxLat (map viewport)"
// @Param        sort          query string  false "trust | freshness (default: recommendation score)"
// @Param        limit         query int     false "page size (<=100, default 20)"
// @Param        offset        query int     false "page offset"
// @Param        cursor        query string  false "keyset cursor from a previous response's next_cursor (default ordering only)"
// @Success      200 {object} httpx.Envelope
// @Router       /v1/places [get]
func (a *api) listPlaces(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	if msg := validateQuery(q); msg != "" {
		httpx.Error(w, http.StatusBadRequest, "invalid_parameter", msg)
		return
	}
	limit := clampInt(atoiOr(q.Get("limit"), 20), 1, auth.PlanFromContext(req.Context()).MaxPageSize)
	offset := maxInt(atoiOr(q.Get("offset"), 0), 0)
	params := store.PlacesParams{
		City:         q.Get("city"),
		Country:      q.Get("country"),
		Category:     q.Get("category"),
		EntityType:   q.Get("type"),
		Q:            q.Get("q"),
		MinSources:   atoiOr(q.Get("min_sources"), 0),
		MinPlatforms: atoiOr(q.Get("min_platforms"), 0),
		MaxSourceAge: maxSourceAge(q),
		FreshOnly:    q.Get("fresh_only") == "true",
		Sort:         q.Get("sort"),
		Cursor:       q.Get("cursor"),
		Limit:        limit,
		Offset:       offset,
	}
	if err := applyGeo(q, &params); err != nil { // near=/radius_km=/bbox=
		httpx.Error(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		return
	}
	places, next, err := a.db.ListPlaces(req.Context(), params)
	if err != nil {
		log.Printf("places: %v", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "could not load places")
		return
	}
	meta := map[string]any{"count": len(places), "limit": limit, "offset": offset}
	if next != "" {
		meta["next_cursor"] = next
	}
	httpx.JSON(w, http.StatusOK, places, meta)
}

// getPlace godoc
// @Summary      One place with all its sourced evidence ("receipts")
// @Description  The product's moat: returns the entity plus every source backing it (platform, title, url, creator, date), each with its stance and raw claims.
// @Tags         places
// @Produce      json
// @Param        slug path  string true  "entity slug (unique per destination), or the global entity UUID for an unambiguous lookup"
// @Param        city query string false "destination slug to disambiguate a slug shared across cities; when omitted and the slug collides, meta.ambiguous + meta.candidates are returned"
// @Success      200 {object} httpx.Envelope
// @Failure      404 {object} httpx.Envelope
// @Router       /v1/places/{slug} [get]
func (a *api) getPlace(w http.ResponseWriter, req *http.Request) {
	slug := chi.URLParam(req, "slug")
	// A slug is unique only per destination, so `?city=<slug>` (or passing the global poi
	// UUID as the path param) disambiguates a collision — otherwise we return the best match
	// and flag the collision below (audit P0.3).
	city := strings.TrimSpace(req.URL.Query().Get("city"))
	place, err := a.db.GetPlace(req.Context(), slug, city)
	if err != nil {
		log.Printf("place %q (city=%q): %v", slug, city, err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "could not load place")
		return
	}
	if place == nil {
		httpx.Error(w, http.StatusNotFound, "not_found", "no place with that slug")
		return
	}
	// Full structured claims are a Pro+ feature, but anonymous/free callers still get a
	// TEASER: every source (the "receipts": platform, title, url, creator, stance) PLUS
	// the extracted claims from the single top (best-corroborated) source. Evidence is
	// ordered best-first, so index 0 is that top source. Pro/Enterprise get every
	// source's claims. This keeps the provenance story visible to everyone (and the demo
	// rich without a key) while making "see every source's claims" the real Pro upsell.
	plan := auth.PlanFromContext(req.Context())
	if !plan.FullEvidence {
		for i := range place.Evidence {
			if i == 0 {
				continue // teaser: keep the top source's claims
			}
			place.Evidence[i].Claims = json.RawMessage("[]")
		}
	}
	meta := map[string]any{
		"evidence_count": len(place.Evidence),
		"full_evidence":  plan.FullEvidence, // false -> claims are the top-source teaser only
	}
	// If the caller used a bare slug (no city, not a UUID) and it collides across
	// destinations, say so explicitly and list the alternatives so they can re-request
	// with ?city=<slug> — rather than silently returning a possibly-wrong entity (P0.3).
	if city == "" && !uuidLike(slug) {
		if cands, cerr := a.db.PlaceSlugCandidates(req.Context(), slug); cerr == nil && len(cands) > 1 {
			meta["ambiguous"] = true
			meta["resolved_city"] = place.City
			meta["candidates"] = cands
		}
	}
	httpx.JSON(w, http.StatusOK, place, meta)
}

// uuidLike reports whether a path value is a canonical UUID (a globally-unique poi id),
// in which case GetPlace resolves it directly and no slug-collision check is needed.
var uuidLikeRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func uuidLike(s string) bool { return uuidLikeRe.MatchString(s) }

// listCities godoc
// @Summary      Destinations with live entity counts
// @Description  Cities/regions with a live count of the active entities anchored to each, busiest first.
// @Tags         cities
// @Produce      json
// @Param        country    query string false "e.g. India"
// @Param        type       query string false "city | region"
// @Param        q          query string false "name search"
// @Param        min_places query int    false "only destinations with >= N entities"
// @Param        limit      query int    false "page size (<=100)"
// @Param        offset     query int    false "page offset"
// @Success      200 {object} httpx.Envelope
// @Router       /v1/cities [get]
func (a *api) listCities(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	if msg := validateQuery(q); msg != "" {
		httpx.Error(w, http.StatusBadRequest, "invalid_parameter", msg)
		return
	}
	limit := clampInt(atoiOr(q.Get("limit"), 20), 1, auth.PlanFromContext(req.Context()).MaxPageSize)
	offset := maxInt(atoiOr(q.Get("offset"), 0), 0)
	params := store.CitiesParams{
		Country:   q.Get("country"),
		Type:      q.Get("type"),
		Q:         q.Get("q"),
		MinPlaces: atoiOr(q.Get("min_places"), 0),
		Limit:     limit,
		Offset:    offset,
	}
	cities, err := a.db.ListCities(req.Context(), params)
	if err != nil {
		log.Printf("cities: %v", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "could not load cities")
		return
	}
	meta := map[string]any{"count": len(cities), "limit": limit, "offset": offset}
	httpx.JSON(w, http.StatusOK, cities, meta)
}

// listEntities godoc
// @Summary      Entity taxonomy, or entities of a type
// @Description  Without type=: the taxonomy (each entity_type + count) for category discovery. With type=<t>: entities of that type, using the same filters/paging as /v1/places.
// @Tags         entities
// @Produce      json
// @Param        type          query string  false "entity_type to list; omit for the taxonomy"
// @Param        q             query string  false "fuzzy name search"
// @Param        min_sources   query int     false "min distinct sources"
// @Param        min_platforms query int     false "min distinct platforms"
// @Param        fresh_only    query boolean false "drop stale volatile places"
// @Param        near          query string  false "lat,lng for radius search"
// @Param        radius_km     query number  false "radius (km) for near="
// @Param        bbox          query string  false "minLng,minLat,maxLng,maxLat"
// @Param        sort          query string  false "trust | freshness"
// @Param        limit         query int     false "page size (<=100)"
// @Param        offset        query int     false "page offset"
// @Param        cursor        query string  false "keyset cursor from a previous response's next_cursor (default ordering only)"
// @Success      200 {object} httpx.Envelope
// @Router       /v1/entities [get]
func (a *api) listEntities(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	if msg := validateQuery(q); msg != "" {
		httpx.Error(w, http.StatusBadRequest, "invalid_parameter", msg)
		return
	}
	typ := q.Get("type")
	if typ == "" {
		types, err := a.db.ListEntityTypes(req.Context())
		if err != nil {
			log.Printf("entity types: %v", err)
			httpx.Error(w, http.StatusInternalServerError, "internal", "could not load entity types")
			return
		}
		httpx.JSON(w, http.StatusOK, types, map[string]any{"count": len(types)})
		return
	}
	// ?type=... -> reuse the places query, pinned to this entity_type.
	limit := clampInt(atoiOr(q.Get("limit"), 20), 1, auth.PlanFromContext(req.Context()).MaxPageSize)
	offset := maxInt(atoiOr(q.Get("offset"), 0), 0)
	eparams := store.PlacesParams{
		EntityType:   typ,
		City:         q.Get("city"),
		Country:      q.Get("country"),
		Category:     q.Get("category"),
		Q:            q.Get("q"),
		MinSources:   atoiOr(q.Get("min_sources"), 0),
		MinPlatforms: atoiOr(q.Get("min_platforms"), 0),
		MaxSourceAge: maxSourceAge(q),
		FreshOnly:    q.Get("fresh_only") == "true",
		Sort:         q.Get("sort"),
		Cursor:       q.Get("cursor"),
		Limit:        limit,
		Offset:       offset,
	}
	applyGeo(q, &eparams)
	places, next, err := a.db.ListPlaces(req.Context(), eparams)
	if err != nil {
		log.Printf("entities type=%q: %v", typ, err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "could not load entities")
		return
	}
	meta := map[string]any{"type": typ, "count": len(places), "limit": limit, "offset": offset}
	if next != "" {
		meta["next_cursor"] = next
	}
	httpx.JSON(w, http.StatusOK, places, meta)
}

// rateLimitMiddleware enforces the caller's plan budget via Redis. It keys on the
// API key id when authenticated, else the client IP (so anonymous abuse is capped
// per-IP). It always sets RateLimit-* headers and 429s when over budget; if the
// limiter is disabled or errors, it lets the request through (fail-open).
func rateLimitMiddleware(l *ratelimit.Limiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !l.Enabled() {
				next.ServeHTTP(w, r)
				return
			}
			plan := auth.PlanFromContext(r.Context())
			id := auth.KeyIDFromContext(r.Context())
			if id == "" {
				id = "ip:" + clientIP(r)
			}
			id = plan.Name + ":" + id // separate buckets per tier
			res, err := l.Allow(r.Context(), id, plan.RequestsPerMin, plan.RequestsPerDay)
			if err == nil {
				w.Header().Set("RateLimit-Limit", strconv.Itoa(res.Limit))
				w.Header().Set("RateLimit-Remaining", strconv.Itoa(res.Remaining))
				w.Header().Set("RateLimit-Reset", strconv.Itoa(res.ResetSec))
				if !res.Allowed {
					w.Header().Set("Retry-After", strconv.Itoa(res.ResetSec))
					httpx.Error(w, http.StatusTooManyRequests, "rate_limited",
						"rate limit exceeded for your plan — slow down, or use an API key for a higher tier")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// clientIP is the caller's IP (middleware.RealIP has already resolved it into
// RemoteAddr); strip the port.
func clientIP(r *http.Request) string {
	ip := r.RemoteAddr
	if i := strings.LastIndex(ip, ":"); i != -1 {
		ip = ip[:i]
	}
	return ip
}

// atoiOr parses s as an int, falling back to def on empty/invalid input — so a
// missing or junk ?limit= never errors the request, it just uses the default.
func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

func clampInt(n, lo, hi int) int {
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// maxSourceAge reads the explicit max_source_age_days filter (0 = no filter).
// fresh_only is handled separately (band-aware) via PlacesParams.FreshOnly.
func maxSourceAge(q url.Values) int {
	return maxInt(atoiOr(q.Get("max_source_age_days"), 0), 0)
}

// applyGeo parses the geo query params onto p. near="lat,lng" (+ optional
// radius_km) enables radius search; bbox="minLng,minLat,maxLng,maxLat" filters to
// a map viewport. Malformed values are ignored (the filter just doesn't apply).
// geoFloat parses a finite coordinate within [lo, hi]; returns an error otherwise so a
// malformed geo filter is a 400, never a silently-ignored (unfiltered) 200 (audit P1.5).
func geoFloat(s string, lo, hi float64, name string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%s must be a number", name)
	}
	if v < lo || v > hi {
		return 0, fmt.Errorf("%s out of range [%g, %g]", name, lo, hi)
	}
	return v, nil
}

// applyGeo parses near=/radius_km=/bbox= into params, validating them. A malformed or
// out-of-range value — or both near= and bbox= at once — is an error (400), rather than
// being dropped so the query silently broadens to the whole dataset.
func applyGeo(q url.Values, p *store.PlacesParams) error {
	near, bbox := q.Get("near"), q.Get("bbox")
	if near != "" && bbox != "" {
		return fmt.Errorf("use either near or bbox, not both")
	}

	if near != "" {
		parts := strings.Split(near, ",")
		if len(parts) != 2 {
			return fmt.Errorf("near must be \"lat,lng\"")
		}
		lat, err := geoFloat(parts[0], -90, 90, "near latitude")
		if err != nil {
			return err
		}
		lng, err := geoFloat(parts[1], -180, 180, "near longitude")
		if err != nil {
			return err
		}
		p.HasNear, p.NearLat, p.NearLng = true, lat, lng
		if rs := q.Get("radius_km"); rs != "" {
			r, err := strconv.ParseFloat(strings.TrimSpace(rs), 64)
			if err != nil || math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 || r > 20000 {
				return fmt.Errorf("radius_km must be a number in (0, 20000]")
			}
			p.RadiusKm = r
		}
	}

	if bbox != "" {
		parts := strings.Split(bbox, ",")
		if len(parts) != 4 {
			return fmt.Errorf("bbox must be \"minLng,minLat,maxLng,maxLat\"")
		}
		var f [4]float64
		// order: minLng, minLat, maxLng, maxLat
		ranges := [4][2]float64{{-180, 180}, {-90, 90}, {-180, 180}, {-90, 90}}
		names := [4]string{"bbox minLng", "bbox minLat", "bbox maxLng", "bbox maxLat"}
		for i, s := range parts {
			v, err := geoFloat(s, ranges[i][0], ranges[i][1], names[i])
			if err != nil {
				return err
			}
			f[i] = v
		}
		if f[0] > f[2] || f[1] > f[3] {
			return fmt.Errorf("bbox min must be <= max (minLng<=maxLng, minLat<=maxLat)")
		}
		p.HasBBox, p.BBox = true, f
	}
	return nil
}

// Input-validation limits for the read endpoints. These are defense-in-depth and
// abuse-prevention, NOT injection protection: every value already reaches SQL as a
// bound parameter (store.go), so injection is impossible by construction. The point
// here is to reject malformed/pathological input with an explicit 400 instead of
// silently ignoring it (an unknown sort) or letting it run an expensive scan (a
// multi-KB q, a billion-row offset). Audit items 3.3 / 6.3.
const (
	maxQLen          = 120    // a search term, not a document
	maxFilterLen     = 60     // city/country/category/type are short enum-ish values
	maxCount         = 10000  // nothing in the graph is corroborated by >10k sources
	maxOffset        = 100000 // past this, callers must use the keyset cursor
	maxSourceAgeDays = 36500  // 100 years — effectively "any", but bounded
)

// allowedSorts is the ORDER BY allow-list. store.go maps these to fixed clauses and
// ignores anything else; validating here turns that silent fallback into a clean 400.
var allowedSorts = map[string]bool{"": true, "trust": true, "freshness": true}

// enumIdent is the shape of our enum-ish filters: destination slugs ("port-blair"),
// country ("India"), poi_category ("street_food"), entity_type ("performing_art").
// Letters/digits/space/underscore/hyphen only — rejects quotes, semicolons, parens,
// '%', etc. with a clear message (again: not needed for injection, just hygiene).
var enumIdent = regexp.MustCompile(`^[A-Za-z0-9 _-]+$`)

// validateQuery returns a human-readable reason the query params are invalid, or ""
// if they're acceptable. Callers 400 with the reason. It never restricts q's charset
// (free-text search may contain apostrophes, etc.) — only its length.
func validateQuery(q url.Values) string {
	if !allowedSorts[q.Get("sort")] {
		return "invalid sort: expected one of trust, freshness (or omit for best match)"
	}
	if len(q.Get("q")) > maxQLen {
		return fmt.Sprintf("q is too long: max %d characters", maxQLen)
	}
	for _, f := range []string{"city", "country", "category", "type"} {
		v := q.Get(f)
		if v == "" {
			continue
		}
		if len(v) > maxFilterLen {
			return fmt.Sprintf("%s is too long: max %d characters", f, maxFilterLen)
		}
		if !enumIdent.MatchString(v) {
			return fmt.Sprintf("%s has invalid characters: use letters, digits, spaces, - or _", f)
		}
	}
	for _, n := range []string{"min_sources", "min_platforms", "min_places"} {
		if s := q.Get(n); s != "" {
			if v, err := strconv.Atoi(s); err != nil || v < 0 || v > maxCount {
				return fmt.Sprintf("%s must be an integer between 0 and %d", n, maxCount)
			}
		}
	}
	if s := q.Get("limit"); s != "" {
		if v, err := strconv.Atoi(s); err != nil || v < 1 {
			return "limit must be a positive integer"
		}
	}
	if s := q.Get("offset"); s != "" {
		if v, err := strconv.Atoi(s); err != nil || v < 0 || v > maxOffset {
			return fmt.Sprintf("offset must be between 0 and %d — use cursor for deeper pagination", maxOffset)
		}
	}
	if s := q.Get("max_source_age_days"); s != "" {
		if v, err := strconv.Atoi(s); err != nil || v < 0 || v > maxSourceAgeDays {
			return fmt.Sprintf("max_source_age_days must be between 0 and %d", maxSourceAgeDays)
		}
	}
	return ""
}
