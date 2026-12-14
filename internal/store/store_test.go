package store

import (
	"math"
	"testing"
	"time"
)

func TestComputeTrust(t *testing.T) {
	// A single source on one platform should score low.
	if got := computeTrust(1, 1, nil).Score; got >= 0.3 {
		t.Errorf("single source: want < 0.3, got %v", got)
	}
	// Plenty of sources across 3 platforms saturates to 1.0.
	if got := computeTrust(9, 3, nil).Score; got != 1.0 {
		t.Errorf("well-corroborated: want 1.0, got %v", got)
	}
	// Breadth saturates at 4 sources, so 5 and 9 score the same.
	if computeTrust(5, 3, nil).Score != computeTrust(9, 3, nil).Score {
		t.Error("breadth should saturate at 4 sources")
	}
	// More platforms (diversity) must raise the score.
	if computeTrust(4, 1, nil).Score >= computeTrust(4, 3, nil).Score {
		t.Error("platform diversity should raise the score")
	}
	// Guard: 0 platforms / 0 sources must never produce a negative score.
	if got := computeTrust(0, 0, nil).Score; got != 0 {
		t.Errorf("no evidence: want 0, got %v", got)
	}
	// The score always stays within [0,1].
	for _, c := range []struct{ s, p int }{{0, 0}, {1, 0}, {1, 1}, {4, 2}, {99, 9}} {
		if got := computeTrust(c.s, c.p, nil).Score; got < 0 || got > 1 {
			t.Errorf("score out of [0,1]: sources=%d platforms=%d -> %v", c.s, c.p, got)
		}
	}
}

func TestComputeFreshnessEnduringIsNil(t *testing.T) {
	for _, et := range []string{"sport", "festival", "art_form", "craft", "cuisine"} {
		if computeFreshness(et, nil, nil) != nil {
			t.Errorf("%s is enduring: freshness should be nil", et)
		}
	}
}

func TestComputeFreshnessVolatile(t *testing.T) {
	cat := "restaurant"
	recent := time.Now().AddDate(0, 0, -10)
	if f := computeFreshness("poi", &cat, &recent); f == nil || f.Label != "fresh" {
		t.Errorf("recent restaurant: want fresh, got %+v", f)
	}
	old := time.Now().AddDate(-3, 0, 0)
	if f := computeFreshness("poi", &cat, &old); f == nil || f.Label != "stale" {
		t.Errorf("3y-old restaurant: want stale, got %+v", f)
	}
	if f := computeFreshness("poi", &cat, nil); f == nil || f.Label != "unknown" {
		t.Errorf("no date: want unknown, got %+v", f)
	}
}

// TestTrustSortMatchesScore locks the `sort=trust` ordering to the displayed trust.score
// (audit P1.4): the SQL ORDER BY mirrors trustScore, so this checks trustScore is the
// formula the score uses and is monotonic in both inputs.
func TestTrustSortMatchesScore(t *testing.T) {
	// trustScore is exactly what computeTrust exposes (pre-rounding).
	for _, c := range []struct{ src, plats int }{{1, 1}, {4, 3}, {2, 2}, {10, 1}, {0, 0}} {
		if diff := trustScore(c.src, c.plats) - computeTrust(c.src, c.plats, nil).Score; diff > 0.01 || diff < -0.01 {
			t.Errorf("trustScore(%d,%d) diverges from computeTrust score by %v", c.src, c.plats, diff)
		}
	}
	// More sources never lowers the score; more platforms never lowers it.
	if trustScore(4, 2) <= trustScore(1, 2) {
		t.Error("more sources should not lower trust")
	}
	if trustScore(3, 3) <= trustScore(3, 1) {
		t.Error("more platforms should not lower trust")
	}
	// Sources are weighted above platforms (0.70 vs 0.30): max breadth, one platform
	// outranks min breadth, max diversity — the exact ordering the SQL now produces.
	if trustScore(4, 1) <= trustScore(1, 3) {
		t.Error("source breadth should outweigh platform diversity")
	}
}

func TestCursorRoundTrip(t *testing.T) {
	// Real cursor ids are poi UUIDs; decodeCursor validates that (audit P1.5).
	const uid = "11111111-2222-3333-4444-555555555555"
	tok := encodeCursor(0.5639, uid)
	s, id, ok := decodeCursor(tok)
	if !ok || id != uid || s != 0.5639 {
		t.Errorf("round trip failed: score=%v id=%q ok=%v", s, id, ok)
	}
	if _, _, ok := decodeCursor("!!!not-base64!!!"); ok {
		t.Error("garbage cursor should not decode")
	}
	// A syntactically valid token whose id is NOT a uuid must be rejected (never reach PG).
	if _, _, ok := decodeCursor(encodeCursor(0.5, "'; drop table--")); ok {
		t.Error("non-uuid cursor id should not decode")
	}
	if _, _, ok := decodeCursor(encodeCursor(math.Inf(1), uid)); ok {
		t.Error("non-finite score should not decode")
	}
}
