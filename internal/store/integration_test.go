//go:build integration

// Integration tests for the real SQL layer (audit P2.1). These run ONLY under
//
//	go test -tags integration ./internal/store/...
//
// and require TEST_DATABASE_URL to point at a Postgres with the Khoj schema seeded (the
// migrations applied + some rows). They are skipped — not failed — when that env var is
// unset, so the default `go test ./...` stays hermetic (no DB, no network). The assertions
// are data-INDEPENDENT (shapes, invariants, pagination determinism), so they pass against
// any non-empty seed rather than hard-coding fixture ids.
package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func testStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run store integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return New(pool), ctx
}

func TestIntegrationStats(t *testing.T) {
	s, ctx := testStore(t)
	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.Places < 0 || st.Sources < 0 || st.Claims < 0 {
		t.Errorf("negative counts in stats: %+v", st)
	}
}

func TestIntegrationListPlacesRespectsLimit(t *testing.T) {
	s, ctx := testStore(t)
	rows, _, err := s.ListPlaces(ctx, PlacesParams{Limit: 3})
	if err != nil {
		t.Fatalf("ListPlaces: %v", err)
	}
	if len(rows) > 3 {
		t.Errorf("Limit not honored: got %d rows", len(rows))
	}
}

// Keyset pagination must not repeat a row across pages (audit P2.1: cursor determinism).
func TestIntegrationCursorPaginationNoOverlap(t *testing.T) {
	s, ctx := testStore(t)
	page1, cursor, err := s.ListPlaces(ctx, PlacesParams{Limit: 5})
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if cursor == "" || len(page1) < 5 {
		t.Skip("not enough seeded rows for a second page")
	}
	page2, _, err := s.ListPlaces(ctx, PlacesParams{Limit: 5, Cursor: cursor})
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	seen := map[string]bool{}
	for _, p := range page1 {
		seen[p.Slug+"|"+p.City] = true
	}
	for _, p := range page2 {
		if seen[p.Slug+"|"+p.City] {
			t.Errorf("row %q/%q appears on both pages", p.City, p.Slug)
		}
	}
}

// Resolving a listed place by its slug (and slug+city) must return that same entity —
// exercises the P0.3 collision-safe GetPlace path end-to-end.
func TestIntegrationGetPlaceBySlugAndCity(t *testing.T) {
	s, ctx := testStore(t)
	rows, _, err := s.ListPlaces(ctx, PlacesParams{Limit: 1})
	if err != nil {
		t.Fatalf("ListPlaces: %v", err)
	}
	if len(rows) == 0 {
		t.Skip("no rows seeded")
	}
	want := rows[0]
	got, err := s.GetPlace(ctx, want.Slug, want.City)
	if err != nil {
		t.Fatalf("GetPlace(slug, city): %v", err)
	}
	if got == nil {
		t.Fatalf("GetPlace returned nil for a slug that ListPlaces returned")
	}
	if got.Slug != want.Slug || got.City != want.City {
		t.Errorf("resolved wrong entity: got %q/%q want %q/%q", got.City, got.Slug, want.City, want.Slug)
	}
}
