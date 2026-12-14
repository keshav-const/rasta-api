// Package store is the data-access layer over the Rasta graph in Supabase Postgres.
// It wraps a pgxpool.Pool; every method runs a short query and returns — we never
// hold a connection across other work (the Supabase pooler drops idle connections).
//
// M1 hand-writes queries with pgx to get moving; later milestones introduce sqlc
// (type-safe codegen from queries/*.sql) for the larger read surface.
package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Stats are the headline graph numbers (for /v1/stats + the landing page).
type Stats struct {
	Places  int `json:"places"`
	Cities  int `json:"cities"`
	Sources int `json:"sources"`
	Claims  int `json:"claims"`
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.pool.QueryRow(ctx, `
		select
			(select count(*) from points_of_interest where is_active),
			(select count(*) from destinations),
			-- Only sources whose evidence is actually live in the graph. A source is
			-- 'resolved' once its extracted entities/claims have been folded in; the
			-- other statuses (failed, gated, transcript_fetched) contributed nothing,
			-- so counting them would inflate the public provenance number (audit 7.1).
			(select count(*) from sources where status = 'resolved'),
			(select coalesce(sum(jsonb_array_length(claims)), 0)
			   from entity_evidence where jsonb_typeof(claims) = 'array')
	`).Scan(&st.Places, &st.Cities, &st.Sources, &st.Claims)
	return st, err
}

// Trust is Rasta's provenance signal — how well-sourced an entity is, as opposed
// to how good the place is (that's Score). This is the product's headline: you can
// see, and filter by, how strongly a fact is corroborated.
type Trust struct {
	Sources      int     `json:"sources"`       // distinct sources backing it
	Platforms    int     `json:"platforms"`     // distinct platforms (cross-platform = stronger)
	LatestSource *string `json:"latest_source"` // YYYY-MM-DD of the newest source, nullable
	Score        float64 `json:"score"`         // 0..1 corroboration score (see computeTrust)
}

// computeTrust turns the raw provenance counts into a 0..1 corroboration score.
// It rewards INDEPENDENT corroboration over a single loud source:
//   - breadth   (0.70): more distinct sources — saturates at 4
//   - diversity (0.30): more distinct PLATFORMS — a YouTube+Wikipedia+blog claim
//     is far more trustworthy than three of the same kind
//
// Recency is deliberately NOT a factor. "Trust" here means how well-corroborated a
// fact is, which is time-independent: a centuries-old art form backed by 3 sources
// is no less corroborated because our newest ingested source is a few years old.
// Letting source-age drag the score would penalize enduring/cultural entities for
// our own ingestion gaps and force a perpetual re-scraping treadmill. We still
// expose `latest_source` as plain information for callers who want freshness — it
// just doesn't move the score. (A separate, type-aware "freshness" signal for
// volatile places — restaurants that may have closed — can come later.)
// The weights live here (not in the DB) so they're one testable place to tune.
// trustScore is the single source of truth for the corroboration score: 0.70*breadth +
// 0.30*diversity, clamped to [0,1]. The `sort=trust` SQL ORDER BY in Places() mirrors this
// expression EXACTLY (least/greatest on ev.src/ev.plats), so the list order matches the
// score shown on each card (audit P1.4). Change both together.
func trustScore(sources, platforms int) float64 {
	breadth := math.Min(float64(sources), 4) / 4
	// 1 platform -> 0, 3+ -> 1. The max(…,0) guards platforms==0 (an entity with no
	// evidence), which would otherwise make diversity negative and drag the score below
	// zero. Score is clamped to [0,1] too, so it can never go negative.
	diversity := math.Min(math.Max(float64(platforms-1), 0), 2) / 2
	return clamp01(0.70*breadth + 0.30*diversity)
}

func computeTrust(sources, platforms int, latest *time.Time) Trust {
	var latestStr *string
	if latest != nil {
		s := latest.Format("2006-01-02")
		latestStr = &s
	}
	score := trustScore(sources, platforms)
	return Trust{
		Sources:      sources,
		Platforms:    platforms,
		LatestSource: latestStr,
		Score:        math.Round(score*100) / 100,
	}
}

func clamp01(x float64) float64 { return math.Max(0, math.Min(1, x)) }

// Freshness is the SEPARATE, time-dependent axis (vs time-independent Trust): how
// current our info is. It only applies to things that can change in the real world,
// so it is nil for enduring entities (an art form or festival can't go "stale").
// For volatile places it decays fast; for semi-stable ones, slowly.
type Freshness struct {
	LatestSource *string `json:"latest_source"`
	AgeDays      *int    `json:"age_days"`
	Score        float64 `json:"score"` // 0..1
	Label        string  `json:"label"` // fresh | aging | stale | unknown
}

// enduringTypes never go stale — freshness is N/A (nil) for them.
var enduringTypes = map[string]bool{
	"art_form": true, "performing_art": true, "craft": true, "festival": true,
	"cuisine": true, "dish": true, "sport": true, "cultural": true,
}

// enduringTypesList is the same set as a slice, for the SQL max_source_age filter
// (enduring entities are never filtered out by age).
var enduringTypesList = []string{
	"art_form", "performing_art", "craft", "festival",
	"cuisine", "dish", "sport", "cultural",
}

// volatileCategories change fast (open/close, prices, menus) — freshness decays fast.
var volatileCategories = map[string]bool{
	"restaurant": true, "cafe": true, "bar": true, "street_food": true, "bakery": true,
	"sweet_shop": true, "hotel": true, "hostel": true, "shop": true, "market": true,
	"mall": true, "salon": true, "coworking": true,
}

// volatileCategoriesList is the same set as a slice, for the fresh_only SQL filter.
var volatileCategoriesList = []string{
	"restaurant", "cafe", "bar", "street_food", "bakery", "sweet_shop",
	"hotel", "hostel", "shop", "market", "mall", "salon", "coworking",
}

// Age (days) at which freshness crosses into "stale" (score 0.33), per band — the
// inverse of computeFreshness's decay. fresh_only uses these so "not stale" means
// the same thing whether you read the label or apply the filter.
//
//	volatile:    180 + (1-0.33)*(900-180)  ≈ 662
//	semi-stable: 730 + (1-0.33)*(3650-730) ≈ 2686
const (
	volatileStaleDays   = 662
	semiStableStaleDays = 2686
)

// computeFreshness returns nil for enduring entities; otherwise a decayed score +
// label from the newest source's age, with a faster decay for volatile categories
// (restaurants/hotels) than for semi-stable ones (monuments/parks). No dated source
// -> "unknown" (we can't vouch for currency), which fresh filters treat as not-fresh.
func computeFreshness(entityType string, category *string, latest *time.Time) *Freshness {
	if enduringTypes[entityType] {
		return nil
	}
	fullDays, zeroDays := 730.0, 3650.0 // semi-stable default (monument, museum, park)
	if category != nil && volatileCategories[*category] {
		fullDays, zeroDays = 180.0, 900.0 // volatile (restaurant, hotel, shop)
	}
	if latest == nil {
		return &Freshness{Score: 0, Label: "unknown"}
	}
	ageDays := time.Since(*latest).Hours() / 24
	score := math.Round(clamp01(1-(ageDays-fullDays)/(zeroDays-fullDays))*100) / 100
	ad := int(ageDays)
	s := latest.Format("2006-01-02")
	label := "stale"
	if score >= 0.66 {
		label = "fresh"
	} else if score >= 0.33 {
		label = "aging"
	}
	return &Freshness{LatestSource: &s, AgeDays: &ad, Score: score, Label: label}
}

// Place is one graph entity as the API exposes it. Pointer fields (*string,
// *float64) are nullable: a cultural entity has no category, and an un-geocoded
// place has no lat/lng — those come back as JSON null instead of 0/"".
type Place struct {
	Slug       string     `json:"slug"`
	Name       string     `json:"name"`
	EntityType string     `json:"entity_type"`
	Category   *string    `json:"category"`
	City       string     `json:"city"`
	Country    string     `json:"country"`
	Lat        *float64   `json:"lat"`
	Lng        *float64   `json:"lng"`
	Sources    int        `json:"sources"`
	Score      float64    `json:"score"`
	Trust      Trust      `json:"trust"`
	Freshness  *Freshness `json:"freshness"`             // null for enduring entities
	DistanceKm *float64   `json:"distance_km,omitempty"` // set only for near= queries
}

// PlacesParams are the supported filters + paging for ListPlaces. Zero values
// mean "not set" (empty string / 0), so callers only fill what they need.
type PlacesParams struct {
	City         string // destination slug, e.g. "jaipur"
	Country      string // e.g. "India"
	Category     string // poi_category, e.g. "temple"
	EntityType   string // poi | activity | festival | craft | art_form | ...
	Q            string // name search
	MinSources   int    // only places backed by >= N distinct sources
	MinPlatforms int    // only places corroborated across >= N distinct platforms
	MaxSourceAge int    // days: drop places whose newest source is older (explicit)
	FreshOnly    bool   // drop entities whose freshness label would be "stale" (band-aware)
	//                     Both skip enduring entities — they can't go stale.
	HasNear  bool    // radius search around a point (haversine)
	NearLat  float64 // used when HasNear
	NearLng  float64
	RadiusKm float64    // optional; 0 = no radius cap, just sort by distance
	HasBBox  bool       // map-viewport filter
	BBox     [4]float64 // minLng, minLat, maxLng, maxLat
	Sort     string     // "" (recommendation score) | "trust" | "freshness"
	Cursor   string     // opaque keyset cursor (default ordering only); supersedes Offset
	Limit    int
	Offset   int
}

// Cursor pagination encodes the last row's (score, id) as an opaque token. The
// next page is everything ordered strictly after it — keyset pagination, which
// avoids offset's scan-and-skip cost and its skip/duplicate anomalies when rows
// change between pages. Only valid for the default ordering (score desc, id desc).
func encodeCursor(score float64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%g|%s", score, id)))
}

func decodeCursor(tok string) (score float64, id string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return 0, "", false
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return 0, "", false
	}
	score, err = strconv.ParseFloat(parts[0], 64)
	if err != nil || math.IsInf(score, 0) || math.IsNaN(score) {
		return 0, "", false
	}
	// The id half is compared against poi.id (uuid). A malformed id would otherwise reach
	// Postgres and 500; reject it here so a junk cursor just falls back to the first page.
	if !uuidRe.MatchString(parts[1]) {
		return 0, "", false
	}
	return score, parts[1], true
}

// ListPlaces returns active entities matching the filters, highest-scored first.
// The SQL is built dynamically but ALWAYS parameterized ($1, $2, …) — values go
// through pgx as parameters, never string-concatenated, so SQL injection is
// impossible by construction.
func (s *Store) ListPlaces(ctx context.Context, p PlacesParams) ([]Place, string, error) {
	// Keyset cursor pagination applies only to the default ordering (there's no
	// stable single key to page a trust/freshness/distance/similarity sort on).
	defaultOrder := p.Sort == "" && !p.HasNear && p.Q == ""
	where := []string{"poi.is_active"}
	var args []any
	// add appends one arg and records a condition that references it by position.
	add := func(condFmt string, val any) {
		args = append(args, val)
		where = append(where, fmt.Sprintf(condFmt, len(args)))
	}
	if p.City != "" {
		add("d.slug = $%d", p.City)
	}
	if p.Country != "" {
		add("d.country = $%d", p.Country)
	}
	if p.Category != "" {
		add("poi.poi_category = $%d", p.Category)
	}
	if p.EntityType != "" {
		add("poi.entity_type = $%d", p.EntityType)
	}
	if p.MinSources > 0 {
		add("poi.frequency_count >= $%d", p.MinSources)
	}
	if p.MinPlatforms > 0 {
		add("ev.plats >= $%d", p.MinPlatforms) // references the lateral below
	}
	qPos := 0
	if p.Q != "" {
		args = append(args, p.Q)
		qPos = len(args)
		// Hybrid typo-tolerant match: case-insensitive substring (ILIKE) OR WORD similarity.
		// We use word_similarity (query vs the closest WORD in the name), not whole-string
		// similarity, because names are often multi-word ("Naini Lake, Nainital"): a short
		// typo'd query ("nanital") scores low against the whole string but high against the
		// matching word, so this returns the full set where whole-string '%' dropped the
		// longer-named rows. Explicit 0.5 threshold (not the '<%' operator) so it's controllable
		// here; 0.5 sits above prefix collisions ("haldwani" vs "haldiram's" ~0.44, a false
		// positive) and below genuine typos ("nanital" vs "nainital" ~0.75). Exact/substring
		// queries still match via ILIKE regardless. Both sides lower()ed because
		// pg_trgm is case-SENSITIVE (ILIKE already isn't). '%%' is a literal % after fmt.
		where = append(where, fmt.Sprintf(
			"(poi.name ILIKE '%%' || $%d || '%%' OR word_similarity(lower($%d), lower(poi.name)) >= 0.5)",
			qPos, qPos))
	}
	if p.MaxSourceAge > 0 {
		// Enduring types always pass (they can't go stale); everything else passes
		// only if its newest source is within the explicit window. Two params.
		args = append(args, enduringTypesList, p.MaxSourceAge)
		where = append(where, fmt.Sprintf(
			"(poi.entity_type = any($%d) or ev.latest >= current_date - $%d::int)",
			len(args)-1, len(args)))
	}
	if p.FreshOnly {
		// Band-aware "not stale": enduring always pass; volatile vs semi-stable use
		// their own stale cutoff so this matches the freshness label exactly.
		args = append(args, enduringTypesList, volatileCategoriesList)
		e, v := len(args)-1, len(args)
		where = append(where, fmt.Sprintf(
			"(poi.entity_type = any($%d) "+
				"or (coalesce(poi.poi_category = any($%d), false) and ev.latest >= current_date - %d) "+
				"or (not coalesce(poi.poi_category = any($%d), false) and ev.latest >= current_date - %d))",
			e, v, volatileStaleDays, v, semiStableStaleDays))
	}

	// Geo: radius search around a point (haversine, km) and/or a bbox (map viewport).
	distSelect := "null::float8"
	distExpr := ""
	if p.HasNear {
		args = append(args, p.NearLat)
		latPos := len(args)
		args = append(args, p.NearLng)
		lngPos := len(args)
		// Haversine in km. least/greatest guard acos's domain against FP rounding.
		distExpr = fmt.Sprintf(
			"6371 * acos(least(1, greatest(-1, "+
				"cos(radians($%d))*cos(radians(poi.lat))*cos(radians(poi.lng)-radians($%d)) "+
				"+ sin(radians($%d))*sin(radians(poi.lat)))))",
			latPos, lngPos, latPos)
		distSelect = distExpr
		where = append(where, "poi.lat is not null")
		if p.RadiusKm > 0 {
			args = append(args, p.RadiusKm)
			where = append(where, fmt.Sprintf("%s <= $%d", distExpr, len(args)))
		}
	}
	if p.HasBBox {
		// BBox = [minLng, minLat, maxLng, maxLat]
		args = append(args, p.BBox[0], p.BBox[1], p.BBox[2], p.BBox[3])
		n := len(args)
		where = append(where, fmt.Sprintf(
			"poi.lng between $%d and $%d and poi.lat between $%d and $%d",
			n-3, n-1, n-2, n))
	}

	// Keyset pagination: the cursor holds the last row's (score, id); the next page
	// is everything strictly after it in the default ordering. Tuple comparison needs
	// both keys descending, which is why the tiebreaker below is `poi.id desc`.
	useCursor := false
	if defaultOrder && p.Cursor != "" {
		if cs, cid, ok := decodeCursor(p.Cursor); ok {
			args = append(args, cs, cid)
			where = append(where, fmt.Sprintf(
				"(coalesce(poi.recommendation_score,0), poi.id) < ($%d, $%d::uuid)",
				len(args)-1, len(args)))
			useCursor = true
		}
	}

	// Sort precedence: nearest first (geo), else trust/freshness, else best name
	// match (when searching), else recommendation score. Tiebreaker is id desc so the
	// default ordering is keyset-compatible.
	orderBy := "coalesce(poi.recommendation_score,0) desc, poi.id desc"
	switch {
	case p.HasNear:
		orderBy = "distance_km asc nulls last, poi.id desc"
	case p.Sort == "trust":
		// Order by the SAME expression as the displayed trust.score (computeTrust:
		// 0.70*breadth + 0.30*diversity), so the list order matches the score shown on each
		// card (audit P1.4) — not a separate plats-then-src proxy. Deterministic id tie-break.
		orderBy = "(0.70 * least(coalesce(ev.src,0), 4)/4.0 + " +
			"0.30 * least(greatest(coalesce(ev.plats,0) - 1, 0), 2)/2.0) desc, poi.id desc"
	case p.Sort == "freshness":
		orderBy = "ev.latest desc nulls last, coalesce(poi.recommendation_score,0) desc, poi.id desc"
	case qPos > 0:
		orderBy = fmt.Sprintf(
			"word_similarity(lower($%d), lower(poi.name)) desc, coalesce(poi.recommendation_score,0) desc, poi.id desc", qPos)
	}

	// With a cursor the WHERE already excludes seen rows, so offset is 0.
	offset := p.Offset
	if useCursor {
		offset = 0
	}
	args = append(args, p.Limit, offset)
	// The lateral computes per-entity provenance (distinct sources, distinct
	// platforms, newest source date) from the evidence. idx_evidence_entity makes
	// each one an index lookup; the graph is small, so this is ms-scale. If it ever
	// gets hot, precompute these into columns during scoring (see DECISIONS ADR-007).
	query := fmt.Sprintf(`
		select poi.id::text, poi.slug, poi.name, poi.entity_type, poi.poi_category,
		       d.slug, d.country, poi.lat, poi.lng,
		       coalesce(ev.src, 0), coalesce(ev.plats, 0), ev.latest,
		       coalesce(poi.recommendation_score, 0), %s as distance_km
		from points_of_interest poi
		join destinations d on d.id = poi.destination_id
		left join lateral (
			select count(distinct ee.source_id) as src,
			       count(distinct s.platform)   as plats,
			       max(coalesce(ee.source_upload_date, s.upload_date)) as latest
			from entity_evidence ee
			join sources s on s.id = ee.source_id
			where ee.entity_id = poi.id
		) ev on true
		where %s
		order by %s
		limit $%d offset $%d`,
		distSelect, strings.Join(where, " and "), orderBy, len(args)-1, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close() // guaranteed to run when the function returns

	places := make([]Place, 0) // non-nil empty slice -> serializes as [] not null
	var lastScore float64
	var lastID string
	for rows.Next() {
		var pl Place
		var rowID string
		var plats int
		var latest *time.Time
		var distKm *float64
		if err := rows.Scan(
			&rowID, &pl.Slug, &pl.Name, &pl.EntityType, &pl.Category,
			&pl.City, &pl.Country, &pl.Lat, &pl.Lng,
			&pl.Sources, &plats, &latest, &pl.Score, &distKm,
		); err != nil {
			return nil, "", err
		}
		if distKm != nil {
			r := math.Round(*distKm*100) / 100
			pl.DistanceKm = &r
		}
		pl.Trust = computeTrust(pl.Sources, plats, latest)
		pl.Freshness = computeFreshness(pl.EntityType, pl.Category, latest)
		places = append(places, pl)
		lastScore, lastID = pl.Score, rowID
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	// Emit a next cursor only for the default ordering and only when the page is
	// full (a short page means there's nothing after it).
	next := ""
	if defaultOrder && p.Limit > 0 && len(places) == p.Limit {
		next = encodeCursor(lastScore, lastID)
	}
	return places, next, nil
}

// --- Place detail + evidence (the "receipts" endpoint) ---------------------

// Evidence is one source's testimony about a place: which source said it, how it
// framed the place (stance), and the structured claims it made. This is Rasta's
// moat — every place is backed by citable evidence, not anonymous star ratings.
type Evidence struct {
	Source     EvidenceSource `json:"source"`
	Stance     string         `json:"stance"` // recommended | mentioned | warned_against | mixed
	Strength   *float64       `json:"strength"`
	Confidence *float64       `json:"confidence"`
	// Claims is passed through verbatim from the DB (jsonb): each is roughly
	// {field, value, evidence, timestamp_seconds, confidence}. We keep it as raw
	// JSON so the API never silently drops a claim field the extractor added.
	Claims json.RawMessage `json:"claims"`
}

// EvidenceSource is the citation itself: where a claim came from and who made it.
type EvidenceSource struct {
	Platform   string  `json:"platform"` // youtube | wikipedia | blog | podcast
	Title      *string `json:"title"`
	URL        string  `json:"url"`
	Creator    *string `json:"creator"`
	UploadDate *string `json:"upload_date"` // YYYY-MM-DD, nullable
}

// PlaceDetail is one place plus every source that backs it.
type PlaceDetail struct {
	Place
	Evidence []Evidence `json:"evidence"`
}

const placeSelectCols = `
		select poi.id, poi.slug, poi.name, poi.entity_type, poi.poi_category,
		       dd.slug, dd.country, poi.lat, poi.lng,
		       poi.frequency_count, coalesce(poi.recommendation_score, 0)
		from points_of_interest poi
		join destinations dd on dd.id = poi.destination_id`

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// PlaceRef is a lightweight pointer to a canonical entity — used to disambiguate a
// slug that collides across destinations.
type PlaceRef struct {
	City string `json:"city"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// PlaceSlugCandidates lists every active entity sharing a slug, best-scored first. The
// handler uses it to tell a caller a bare slug was ambiguous (slugs are unique only per
// destination) so they can re-request with ?city=.
func (s *Store) PlaceSlugCandidates(ctx context.Context, slug string) ([]PlaceRef, error) {
	rows, err := s.pool.Query(ctx, `
		select dd.slug, poi.slug, poi.name
		from points_of_interest poi
		join destinations dd on dd.id = poi.destination_id
		where poi.is_active and poi.slug = $1
		order by coalesce(poi.recommendation_score, 0) desc nulls last, poi.id`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlaceRef, 0)
	for rows.Next() {
		var r PlaceRef
		if err := rows.Scan(&r.City, &r.Slug, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetPlace returns one active place together with all of its evidence, or (nil, nil) when
// none matches — the handler turns that into a 404.
//
// Slugs are unique only per destination (init schema `unique(destination_id, slug)`), so a
// bare slug CAN collide across cities (audit P0.3). Resolution:
//   - `key` is a UUID      -> look up by the globally-unique poi id (stable, unambiguous);
//   - `city` is given      -> look up by (destination slug, poi slug) — exact, unambiguous;
//   - otherwise            -> best-scored match for the slug (legacy behaviour), and the
//     handler flags the collision via PlaceSlugCandidates.
//
// Two short queries, each over one pooled connection: the place row, then its evidence.
func (s *Store) GetPlace(ctx context.Context, key, city string) (*PlaceDetail, error) {
	var d PlaceDetail
	var id string // POI uuid, needed for the evidence query

	var row pgx.Row
	switch {
	case uuidRe.MatchString(key):
		row = s.pool.QueryRow(ctx, placeSelectCols+`
			where poi.is_active and poi.id = $1 limit 1`, key)
	case city != "":
		row = s.pool.QueryRow(ctx, placeSelectCols+`
			where poi.is_active and poi.slug = $1 and dd.slug = $2 limit 1`, key, city)
	default:
		row = s.pool.QueryRow(ctx, placeSelectCols+`
			where poi.is_active and poi.slug = $1
			order by poi.recommendation_score desc nulls last, poi.id limit 1`, key)
	}

	err := row.Scan(
		&id, &d.Slug, &d.Name, &d.EntityType, &d.Category,
		&d.City, &d.Country, &d.Lat, &d.Lng, &d.Sources, &d.Score,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // not found, not an error
	}
	if err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `
		select src.platform, src.title, src.url, src.creator_name, ee.source_upload_date,
		       ee.stance, ee.recommendation_strength, ee.extraction_confidence, ee.claims
		from entity_evidence ee
		join sources src on src.id = ee.source_id
		where ee.entity_id = $1
		order by ee.recommendation_strength desc nulls last, ee.created_at desc`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	d.Evidence = make([]Evidence, 0) // [] not null when a place somehow has none
	platforms := map[string]bool{}   // for the trust diversity signal
	var latest *time.Time            // newest source date across the evidence
	for rows.Next() {
		var ev Evidence
		var upload *time.Time // DB `date` scans into time.Time; may be NULL
		if err := rows.Scan(
			&ev.Source.Platform, &ev.Source.Title, &ev.Source.URL, &ev.Source.Creator,
			&upload, &ev.Stance, &ev.Strength, &ev.Confidence, &ev.Claims,
		); err != nil {
			return nil, err
		}
		if ev.Source.Platform != "" {
			platforms[ev.Source.Platform] = true
		}
		if upload != nil {
			if latest == nil || upload.After(*latest) {
				latest = upload
			}
			day := upload.Format("2006-01-02")
			ev.Source.UploadDate = &day
		}
		d.Evidence = append(d.Evidence, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// One evidence row per distinct source (unique(entity_id, source_id)), so the
	// evidence count IS the distinct-source count — same basis as the list endpoint.
	d.Trust = computeTrust(len(d.Evidence), len(platforms), latest)
	d.Freshness = computeFreshness(d.EntityType, d.Category, latest)
	return &d, nil
}

// --- Cities (destinations) -------------------------------------------------

// City is one destination — a country/state/city/region the graph anchors
// entities to — with a LIVE count of the active entities anchored to it.
type City struct {
	Slug    string   `json:"slug"`
	Name    string   `json:"name"`
	Type    string   `json:"type"` // country | state | city | region
	Country string   `json:"country"`
	Lat     *float64 `json:"lat"`
	Lng     *float64 `json:"lng"`
	Places  int      `json:"places"` // active entities anchored here (live count)
}

// CitiesParams are the filters + paging for ListCities. Zero = not set.
type CitiesParams struct {
	Country   string // e.g. "India"
	Type      string // country | state | city | region
	Q         string // name search
	MinPlaces int    // only destinations with >= N active entities
	Limit     int
	Offset    int
}

// ListCities returns destinations with a live count of their active entities,
// busiest first. It GROUPs the places table by destination and counts — the
// count lives in the ON clause (not WHERE) so a destination with zero active
// places still comes back with places=0 (a LEFT JOIN that WHERE-filtered the
// right side would instead drop those rows). min_places is an aggregate filter,
// so it goes in HAVING, not WHERE — still fully parameterized.
func (s *Store) ListCities(ctx context.Context, p CitiesParams) ([]City, error) {
	where := []string{"true"}
	var args []any
	add := func(condFmt string, val any) {
		args = append(args, val)
		where = append(where, fmt.Sprintf(condFmt, len(args)))
	}
	if p.Country != "" {
		add("d.country = $%d", p.Country)
	}
	if p.Type != "" {
		add("d.type = $%d", p.Type)
	}
	if p.Q != "" {
		add("d.name ILIKE '%%' || $%d || '%%'", p.Q)
	}

	having := ""
	if p.MinPlaces > 0 {
		args = append(args, p.MinPlaces)
		having = fmt.Sprintf("having count(poi.id) >= $%d", len(args))
	}

	args = append(args, p.Limit, p.Offset)
	query := fmt.Sprintf(`
		select d.slug, d.name, d.type, d.country, d.lat, d.lng,
		       count(poi.id) as places
		from destinations d
		left join points_of_interest poi
		       on poi.destination_id = d.id and poi.is_active
		where %s
		group by d.id
		%s
		order by places desc, d.name
		limit $%d offset $%d`,
		strings.Join(where, " and "), having, len(args)-1, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cities := make([]City, 0)
	for rows.Next() {
		var c City
		if err := rows.Scan(&c.Slug, &c.Name, &c.Type, &c.Country, &c.Lat, &c.Lng, &c.Places); err != nil {
			return nil, err
		}
		cities = append(cities, c)
	}
	return cities, rows.Err()
}

// --- Entity taxonomy -------------------------------------------------------

// EntityTypeCount is one entity_type and how many active entities have it —
// the taxonomy that powers "browse by category" (poi, festival, sport, ...).
type EntityTypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

// ListEntityTypes returns every entity_type present in the active graph with its
// count, most common first — a single-table GROUP BY, no filters.
func (s *Store) ListEntityTypes(ctx context.Context) ([]EntityTypeCount, error) {
	rows, err := s.pool.Query(ctx, `
		select entity_type, count(*) as n
		from points_of_interest
		where is_active
		group by entity_type
		order by n desc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]EntityTypeCount, 0)
	for rows.Next() {
		var e EntityTypeCount
		if err := rows.Scan(&e.Type, &e.Count); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
