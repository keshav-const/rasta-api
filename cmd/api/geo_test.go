package main

import (
	"net/url"
	"testing"

	"github.com/keshav-const/rasta-api/internal/store"
)

// TestApplyGeo covers audit P1.5: a malformed/out-of-range geo filter must be an error
// (the handler turns it into 400), never silently dropped so the query broadens to the
// whole dataset. Valid filters must parse into params unchanged.
func TestApplyGeo(t *testing.T) {
	bad := map[string]url.Values{
		"near not a pair":       {"near": {"12.9"}},
		"near non-numeric":      {"near": {"abc,def"}},
		"lat out of range":      {"near": {"120,77"}},
		"lng out of range":      {"near": {"12,500"}},
		"radius non-numeric":    {"near": {"12,77"}, "radius_km": {"soon"}},
		"radius negative":       {"near": {"12,77"}, "radius_km": {"-5"}},
		"radius too large":      {"near": {"12,77"}, "radius_km": {"99999"}},
		"bbox wrong arity":      {"bbox": {"1,2,3"}},
		"bbox non-numeric":      {"bbox": {"a,b,c,d"}},
		"bbox min>max lng":      {"bbox": {"80,10,70,20"}},
		"bbox min>max lat":      {"bbox": {"70,30,80,20"}},
		"near and bbox both":    {"near": {"12,77"}, "bbox": {"70,10,80,20"}},
		"bbox lat out of range": {"bbox": {"70,-100,80,20"}},
	}
	for name, v := range bad {
		var p store.PlacesParams
		if err := applyGeo(v, &p); err == nil {
			t.Errorf("%s: expected an error, got none (params would silently broaden)", name)
		}
	}

	// Valid near + radius.
	var p store.PlacesParams
	if err := applyGeo(url.Values{"near": {"26.9124, 75.7873"}, "radius_km": {"5"}}, &p); err != nil {
		t.Fatalf("valid near rejected: %v", err)
	}
	if !p.HasNear || p.NearLat < 26 || p.NearLng < 75 || p.RadiusKm != 5 {
		t.Errorf("near not parsed into params: %+v", p)
	}

	// Valid bbox.
	var p2 store.PlacesParams
	if err := applyGeo(url.Values{"bbox": {"70,10,80,20"}}, &p2); err != nil {
		t.Fatalf("valid bbox rejected: %v", err)
	}
	if !p2.HasBBox || p2.BBox != [4]float64{70, 10, 80, 20} {
		t.Errorf("bbox not parsed into params: %+v", p2)
	}

	// No geo params -> no error, no geo filter.
	var p3 store.PlacesParams
	if err := applyGeo(url.Values{"city": {"jaipur"}}, &p3); err != nil || p3.HasNear || p3.HasBBox {
		t.Errorf("no geo should be a no-op, got err=%v params=%+v", err, p3)
	}
}
