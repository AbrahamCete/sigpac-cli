package sigpac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const h01Parcel1112659123Geom = `{"type":"Polygon","coordinates":[[[-3.7810394314923546,37.77383927314143],[-3.781102746716306,37.77388673148002],[-3.7810591222604586,37.77391971762372],[-3.7810575514917106,37.77391972768201],[-3.780989549945417,37.77387463639302],[-3.7809911198759742,37.77387462633474],[-3.7810394314923546,37.77383927314143]]]}`

func assertFloatNear(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(got) || math.IsInf(got, 0) || math.Abs(got-want) > tol {
		t.Fatalf("%s = %.16f, want %.16f (diff=%g > tol=%g)", label, got, want, math.Abs(got-want), tol)
	}
}

func TestH01CentroidNumericalStability(t *testing.T) {
	t.Run("real 7-position parcel 1112659123 matches 52-digit reference inside bbox", func(t *testing.T) {
		g, err := SummarizeGeometry(json.RawMessage(h01Parcel1112659123Geom), false)
		if err != nil {
			t.Fatalf("SummarizeGeometry failed: %v", err)
		}
		if g == nil || g.Centroid == nil || g.BBox == nil {
			t.Fatalf("missing summary fields: %+v", g)
		}
		wantLon := -3.7810472197197056
		wantLat := 37.77388007193458
		assertFloatNear(t, "centroid lon", g.Centroid[0], wantLon, 1e-12)
		assertFloatNear(t, "centroid lat", g.Centroid[1], wantLat, 1e-12)
		if g.Centroid[0] < g.BBox[0] || g.Centroid[0] > g.BBox[2] || g.Centroid[1] < g.BBox[1] || g.Centroid[1] > g.BBox[3] {
			t.Fatalf("centroid %v escaped bbox %v", g.Centroid, g.BBox)
		}
	})

	t.Run("tiny 0.00001 deg square matches exact center", func(t *testing.T) {
		raw := `{"type":"Polygon","coordinates":[[[-3.78001,37.77000],[-3.78000,37.77000],[-3.78000,37.77001],[-3.78001,37.77001],[-3.78001,37.77000]]]}`
		g, err := SummarizeGeometry(json.RawMessage(raw), false)
		if err != nil {
			t.Fatalf("SummarizeGeometry failed: %v", err)
		}
		assertFloatNear(t, "tiny lon", g.Centroid[0], -3.780005, 1e-12)
		assertFloatNear(t, "tiny lat", g.Centroid[1], 37.770005, 1e-12)
	})
}

func TestH02PolygonHoleSubtraction(t *testing.T) {
	// Shell: [-3.79, 37.77] to [-3.78, 37.78] => area = 0.01 * 0.01 = 1e-4, center = (-3.785, 37.775)
	// Hole:  [-3.789, 37.771] to [-3.784, 37.779] => area = 0.005 * 0.008 = 4e-5, center = (-3.7865, 37.775)
	// Net area = 6e-5.
	// Net cx = (1e-4*(-3.785) - 4e-5*(-3.7865)) / 6e-5 = (-3.785e-4 + 1.5146e-4) / 6e-5 = -3.784
	// Net cy = 37.775
	holeCCW := `[[-3.789,37.771],[-3.784,37.771],[-3.784,37.779],[-3.789,37.779],[-3.789,37.771]]`
	holeCW := `[[-3.789,37.771],[-3.789,37.779],[-3.784,37.779],[-3.784,37.771],[-3.789,37.771]]`
	shell := `[[-3.79,37.77],[-3.78,37.77],[-3.78,37.78],[-3.79,37.78],[-3.79,37.77]]`

	for _, tc := range []struct {
		name string
		hole string
	}{
		{name: "reverse-wound CW hole", hole: holeCW},
		{name: "same-wound CCW hole", hole: holeCCW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"type":"Polygon","coordinates":[%s,%s]}`, shell, tc.hole)
			g, err := SummarizeGeometry(json.RawMessage(raw), false)
			if err != nil {
				t.Fatalf("SummarizeGeometry failed: %v", err)
			}
			assertFloatNear(t, "hole centroid lon", g.Centroid[0], -3.784, 1e-12)
			assertFloatNear(t, "hole centroid lat", g.Centroid[1], 37.775, 1e-12)
		})
	}

	t.Run("MultiPolygon weights components by net area", func(t *testing.T) {
		part2 := `[[-3.77,37.77],[-3.76,37.77],[-3.76,37.78],[-3.77,37.78],[-3.77,37.77]]`
		// part1 with hole: netArea=6e-5, cx=-3.784, cy=37.775
		// part2 no hole:   netArea=1e-4, cx=-3.765, cy=37.775
		// combined cx = (6e-5*(-3.784) + 1e-4*(-3.765)) / 1.6e-4 = -3.772125
		rawWithHole := fmt.Sprintf(`{"type":"MultiPolygon","coordinates":[[%s,%s],[%s]]}`, shell, holeCW, part2)
		rawNoHole := fmt.Sprintf(`{"type":"MultiPolygon","coordinates":[[%s],[%s]]}`, shell, part2)

		gHole, err := SummarizeGeometry(json.RawMessage(rawWithHole), false)
		if err != nil {
			t.Fatalf("MultiPolygon with hole failed: %v", err)
		}
		gPlain, err := SummarizeGeometry(json.RawMessage(rawNoHole), false)
		if err != nil {
			t.Fatalf("MultiPolygon without hole failed: %v", err)
		}
		assertFloatNear(t, "multi with hole lon", gHole.Centroid[0], -3.772125, 1e-12)
		assertFloatNear(t, "multi without hole lon", gPlain.Centroid[0], -3.775, 1e-12)
	})
}

func TestH03ExactDNPKLookupIntegrity(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantNotFnd  bool
		wantUpstErr bool
	}{
		{
			name:        "wrong dn_pk returned is rejected as upstream error",
			body:        `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":11,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":11}}]}`,
			wantUpstErr: true,
		},
		{
			name:        "missing dn_pk property is rejected as upstream error",
			body:        `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":10,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"provincia":23}}]}`,
			wantUpstErr: true,
		},
		{
			name:        "two features returned for exact dn_pk rejected as upstream error",
			body:        `{"type":"FeatureCollection","numberMatched":2,"numberReturned":2,"features":[{"type":"Feature","id":10,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":10}},{"type":"Feature","id":11,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":11}}]}`,
			wantUpstErr: true,
		},
		{
			name:        "contradictory numberMatched=1 with empty features is upstream error not NotFound",
			body:        `{"type":"FeatureCollection","numberMatched":1,"numberReturned":0,"features":[]}`,
			wantUpstErr: true,
		},
		{
			name:       "genuine empty exact miss preserves NotFoundError",
			body:       `{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`,
			wantNotFnd: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			id := int64(10)
			_, err := c.FindParcels(context.Background(), ParcelQuery{DNPK: &id})
			if tt.wantUpstErr {
				var ue *UpstreamError
				if !errors.As(err, &ue) {
					t.Fatalf("expected UpstreamError, got %T: %v", err, err)
				}
			}
			if tt.wantNotFnd {
				var nf *NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("expected NotFoundError, got %T: %v", err, err)
				}
			}
		})
	}
}

func TestH04NullAndUnderflowCoordinatesRejected(t *testing.T) {
	badGeoms := []struct {
		name string
		raw  string
	}{
		{name: "null longitude", raw: `{"type":"Point","coordinates":[null,37.775]}`},
		{name: "null latitude", raw: `{"type":"Point","coordinates":[-3.78,null]}`},
		{name: "underflow 1e-500", raw: `{"type":"Point","coordinates":[1e-500,37.775]}`},
		{name: "null in polygon ring", raw: `{"type":"Polygon","coordinates":[[[null,37.77],[-3.78,37.77],[-3.78,37.78],[null,37.77]]]}`},
	}
	for _, tc := range badGeoms {
		t.Run(tc.name, func(t *testing.T) {
			g, err := SummarizeGeometry(json.RawMessage(tc.raw), false)
			if err == nil {
				t.Fatalf("expected error for %s, got %+v", tc.name, g)
			}
		})
	}

	t.Run("legitimate zero longitude is preserved", func(t *testing.T) {
		g, err := SummarizeGeometry(json.RawMessage(`{"type":"Point","coordinates":[0,37.775]}`), false)
		if err != nil {
			t.Fatalf("legitimate zero failed: %v", err)
		}
		if g.Centroid[0] != 0 || g.Centroid[1] != 37.775 {
			t.Fatalf("unexpected centroid: %v", g.Centroid)
		}
	})
}

func TestM01WireBBoxFidelity(t *testing.T) {
	t.Run("0.0000005,40,0.0500005,40.01 wire bbox stays within 0.05 deg cap", func(t *testing.T) {
		var seenBBox string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenBBox = r.URL.Query().Get("bbox")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		b, err := ParseBBoxString("0.0000005,40,0.0500005,40.01")
		if err != nil {
			t.Fatalf("ParseBBoxString failed: %v", err)
		}
		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.FindParcels(context.Background(), ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 1}})
		if err != nil {
			t.Fatalf("FindParcels failed: %v", err)
		}
		parsedWire, err := ParseBBoxString(seenBBox)
		if err != nil {
			t.Fatalf("wire bbox %q failed validation: %v", seenBBox, err)
		}
		if parsedWire.MaxLon-parsedWire.MinLon > MaxBBoxSpanDeg+1e-12 {
			t.Fatalf("wire bbox %q exceeded 0.05 deg span", seenBBox)
		}
		if res.Query.BBox == nil || *res.Query.BBox != parsedWire.Array() {
			t.Fatalf("summary bbox %v != wire bbox %v", res.Query.BBox, parsedWire.Array())
		}
	})

	t.Run("sub-microdegree bbox does not collapse to zero width on wire", func(t *testing.T) {
		var seenBBox string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenBBox = r.URL.Query().Get("bbox")
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		b, err := ParseBBoxString("-3.7800002,37.7700001,-3.7800001,37.7700002")
		if err != nil {
			t.Fatalf("ParseBBoxString failed: %v", err)
		}
		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		if _, err := c.FindParcels(context.Background(), ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 1}}); err != nil {
			t.Fatalf("FindParcels failed: %v", err)
		}
		parsedWire, err := ParseBBoxString(seenBBox)
		if err != nil {
			t.Fatalf("wire bbox %q collapsed or invalid: %v", seenBBox, err)
		}
		if parsedWire.MinLon >= parsedWire.MaxLon || parsedWire.MinLat >= parsedWire.MaxLat {
			t.Fatalf("wire bbox %q collapsed to zero width/height", seenBBox)
		}
	})

	t.Run("exact decimal over-cap bbox rejected pre-IO", func(t *testing.T) {
		if _, err := ParseBBoxString("0.0000005,40,0.05000050000000001,40.01"); err == nil {
			t.Fatal("expected exact decimal over-cap bbox to be rejected")
		}
	})
}

func TestM02SameOriginRedirectCannotStripQueryGuards(t *testing.T) {
	var targetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bbox") == "" {
			targetHits.Add(1)
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
			return
		}
		http.Redirect(w, r, "/ogcapi/collections/recintos/items?f=json", http.StatusFound)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
	_, err := c.FindParcels(context.Background(), ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 1}})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected UpstreamError blocking guard-stripping redirect, got %T: %v", err, err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("guard-stripping redirect target received %d GETs, want 0", targetHits.Load())
	}
}

func TestM03ContradictoryCountsAndOverLimitRejected(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		limit  int
		offset int
	}{
		{
			name:  "numberMatched=0 numberReturned=4 with 1 feature",
			body:  `{"type":"FeatureCollection","numberMatched":0,"numberReturned":4,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1}}]}`,
			limit: 5,
		},
		{
			name:  "numberReturned=1 with empty features",
			body:  `{"type":"FeatureCollection","numberMatched":10,"numberReturned":1,"features":[]}`,
			limit: 1,
		},
		{
			name:  "2 features returned when limit=1",
			body:  `{"type":"FeatureCollection","numberMatched":2,"numberReturned":2,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1}},{"type":"Feature","id":2,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":2}}]}`,
			limit: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
			_, err := c.FindCrops(context.Background(), SpatialQuery{BBox: &b, Limit: tt.limit, Offset: tt.offset})
			var ue *UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("expected UpstreamError, got %T: %v", err, err)
			}
		})
	}
}

func TestM04AndM05CountProvinceMismatchAndSampleWarning(t *testing.T) {
	t.Run("M04 conflicting province sample invalidates count", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":100,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1,"provincia":3}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		prov := 28
		_, err := c.CountFeatures(context.Background(), CountQuery{Layer: LayerRecintos, Province: &prov})
		var ue *UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("expected UpstreamError on province mismatch, got %T: %v", err, err)
		}
	})

	t.Run("M05 count emits sample warning distinguishing sample from total", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":819959,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.70,40.41]},"properties":{"dn_pk":1,"provincia":28}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		prov := 28
		res, err := c.CountFeatures(context.Background(), CountQuery{Layer: LayerRecintos, Province: &prov})
		if err != nil {
			t.Fatalf("CountFeatures failed: %v", err)
		}
		if len(res.Warnings) == 0 {
			t.Fatal("expected sample warning on CountFeatures when numberMatched > numberReturned")
		}
		joined := strings.ToLower(strings.Join(res.Warnings, " "))
		if !strings.Contains(joined, "sample") || strings.Contains(joined, "--offset") {
			t.Fatalf("unexpected count warning text: %v", res.Warnings)
		}
	})
}

func TestM07CaseVariantFieldAliasesRejected(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "NUMBERMATCHED shadows numberMatched",
			body: `{"type":"FeatureCollection","numberMatched":17,"NUMBERMATCHED":0,"numberReturned":0,"features":[]}`,
		},
		{
			name: "Features shadows features",
			body: `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1}}],"Features":[]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeFeatureCollection([]byte(tc.body))
			var ue *UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("expected UpstreamError for case alias %s, got %T: %v", tc.name, err, err)
			}
		})
	}

	t.Run("geometry case alias rejected", func(t *testing.T) {
		_, err := SummarizeGeometry(json.RawMessage(`{"type":"Point","Type":"Polygon","coordinates":[-3.78,37.77]}`), false)
		if err == nil {
			t.Fatal("expected error for geometry case-variant key")
		}
	})
}

func TestM08InvalidNonemptyGeometryAndSwappedUpstreamLocation(t *testing.T) {
	badShapes := []struct {
		name string
		raw  string
	}{
		{name: "1-position LineString", raw: `{"type":"LineString","coordinates":[[-3.78,37.77]]}`},
		{name: "unclosed 3-position Polygon ring", raw: `{"type":"Polygon","coordinates":[[[-3.79,37.77],[-3.78,37.77],[-3.78,37.78]]]}`},
		{name: "collapsed zero-area Polygon", raw: `{"type":"Polygon","coordinates":[[[-3.79,37.77],[-3.78,37.77],[-3.78,37.77],[-3.79,37.77]]]}`},
	}
	for _, tc := range badShapes {
		t.Run(tc.name, func(t *testing.T) {
			g, err := SummarizeGeometry(json.RawMessage(tc.raw), false)
			if err == nil {
				t.Fatalf("expected error for %s, got %+v", tc.name, g)
			}
		})
	}

	t.Run("swapped upstream SIGPAC coordinates emit feature warning without auto-swap", func(t *testing.T) {
		f := rawFeature{
			Type:       "Feature",
			ID:         json.RawMessage("1"),
			Geometry:   json.RawMessage(`{"type":"Point","coordinates":[37.77,-3.78]}`),
			Properties: map[string]json.RawMessage{"dn_pk": json.RawMessage("1")},
		}
		p := normalizeParcelFeature(f, false)
		if p.Geometry == nil || p.Geometry.Centroid == nil {
			t.Fatalf("expected geometry preserved without auto-swap, got %+v", p.Geometry)
		}
		if p.Geometry.Centroid[0] != 37.77 || p.Geometry.Centroid[1] != -3.78 {
			t.Fatalf("geometry was auto-swapped: %v", p.Geometry.Centroid)
		}
		if len(p.Warnings) == 0 {
			t.Fatal("expected warning flagging implausible SIGPAC location outside Spain")
		}
	})
}

func TestM15RetryPolicyAndBlankRetryAfter(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprintf("HTTP %d does not retry", status), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.Collections(context.Background())
			if err == nil {
				t.Fatalf("expected error on HTTP %d", status)
			}
			if hits.Load() != 1 {
				t.Fatalf("HTTP %d hit count = %d, want 1 (no retry)", status, hits.Load())
			}
		})
	}

	t.Run("HTTP 503 with present blank Retry-After fails closed without retry", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header()["Retry-After"] = []string{"   "}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.Collections(context.Background())
		if err == nil {
			t.Fatal("expected error on 503 with blank Retry-After")
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt on blank Retry-After, got %d", hits.Load())
		}
	})
}

func TestL03DiagnosticsDoNotReflectBodyURLs(t *testing.T) {
	secretURL := "https://evil.example/leak?token=secret123"
	cases := []string{
		fmt.Sprintf(`{"type":%q,"features":[]}`, secretURL),
		fmt.Sprintf(`{"type":"FeatureCollection","features":[],%q:1,%q:2}`, secretURL, secretURL),
	}
	for i, body := range cases {
		_, err := decodeFeatureCollection([]byte(body))
		if err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		if strings.Contains(err.Error(), "evil.example") || strings.Contains(err.Error(), "secret123") {
			t.Fatalf("case %d: error reflected untrusted URL text: %q", i, err.Error())
		}
	}
}

func TestL04CrossLayerCountOverflowDoesNotWrapNegative(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":4611686018427387904,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1}}]}`))
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
	res, err := c.FindLandscape(context.Background(), "all", SpatialQuery{BBox: &b, Limit: 1})
	if err != nil {
		// Returning an UpstreamError is also acceptable, just never negative wrap!
		var ue *UpstreamError
		if errors.As(err, &ue) {
			return
		}
		t.Fatalf("unexpected error: %v", err)
	}
	if res.NumberMatched != nil && *res.NumberMatched < 0 {
		t.Fatalf("cross-layer number_matched wrapped negative: %d", *res.NumberMatched)
	}
	if res.NumberMatched != nil {
		t.Fatalf("expected omitted/nil aggregate number_matched on overflow, got %d", *res.NumberMatched)
	}
}

func TestL05GeometryCollectionMeasureWeightingAndVertexCount(t *testing.T) {
	// Line from (-3.79, 37.77) to (-3.782, 37.77): length 0.008, center = (-3.786, 37.77).
	// Split at (-3.788, 37.77): seg1 len 0.002 center -3.789; seg2 len 0.006 center -3.785.
	// Unweighted avg would be -3.787; length-weighted MUST be -3.786!
	lineRaw := `{"type":"LineString","coordinates":[[-3.79,37.77],[-3.782,37.77]]}`
	gcRaw := `{"type":"GeometryCollection","geometries":[{"type":"LineString","coordinates":[[-3.79,37.77],[-3.788,37.77]]},{"type":"LineString","coordinates":[[-3.788,37.77],[-3.782,37.77]]}]}`

	gl, err := SummarizeGeometry(json.RawMessage(lineRaw), false)
	if err != nil {
		t.Fatalf("LineString failed: %v", err)
	}
	ggc, err := SummarizeGeometry(json.RawMessage(gcRaw), false)
	if err != nil {
		t.Fatalf("GeometryCollection failed: %v", err)
	}
	assertFloatNear(t, "GC centroid lon matches unsplit line", ggc.Centroid[0], gl.Centroid[0], 1e-12)
	assertFloatNear(t, "GC centroid lat matches unsplit line", ggc.Centroid[1], gl.Centroid[1], 1e-12)
	if ggc.VertexCount == nil || *ggc.VertexCount != 4 {
		t.Fatalf("expected GeometryCollection vertex_count=4, got %v", ggc.VertexCount)
	}
}

func TestL09UpstreamJSONDepthExactCeiling(t *testing.T) {
	// 32 open containers -> pass; 33 open containers -> fail.
	nested := func(n int) []byte {
		return []byte(strings.Repeat("[", n) + strings.Repeat("]", n))
	}
	if err := validateUpstreamJSON(nested(maxUpstreamJSONDepth)); err != nil {
		t.Fatalf("depth %d should pass, got %v", maxUpstreamJSONDepth, err)
	}
	if err := validateUpstreamJSON(nested(maxUpstreamJSONDepth + 1)); err == nil {
		t.Fatalf("depth %d should fail, but passed", maxUpstreamJSONDepth+1)
	}
}

func TestL10NextLinkWithUnknownMatchedSignalsTruncation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberReturned":1,"links":[{"rel":"next","href":"http://127.0.0.1/next"}],"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1}}]}`))
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
	res, err := c.FindParcels(context.Background(), ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 1}})
	if err != nil {
		t.Fatalf("FindParcels failed: %v", err)
	}
	if res.NumberMatched != nil {
		t.Fatalf("expected unknown/nil number_matched, got %d", *res.NumberMatched)
	}
	if !res.Truncated || len(res.Warnings) == 0 {
		t.Fatalf("expected truncated=true and continuation warning for rel=next link, got truncated=%v warnings=%v", res.Truncated, res.Warnings)
	}
}

func TestM09CollectionExtentAxesAndNullableTemporalBounds(t *testing.T) {
	t.Run("preserves 4D and 6D CRS84h bboxes and nullable open temporal intervals", func(t *testing.T) {
		body := `{
			"collections": [{
				"id": "recintos",
				"title": "Recintos",
				"extent": {
					"spatial": {
						"crs": "http://www.opengis.net/def/crs/OGC/0/CRS84h",
						"bbox": [[-7, 37, -6, 38], [-7, 37, 120, -6, 38, 190]]
					},
					"temporal": {
						"interval": [
							["2020-01-01T00:00:00Z", null],
							[null, "2026-12-31T23:59:59Z"],
							[null, null]
						]
					}
				}
			}]
		}`
		res, err := decodeCollections([]byte(body))
		if err != nil {
			t.Fatalf("decodeCollections failed: %v", err)
		}
		if res.Count != 1 {
			t.Fatalf("count=%d", res.Count)
		}
		col := res.Collections[0]
		if len(col.SpatialBBox) != 2 {
			t.Fatalf("expected 2 spatial bboxes, got %d", len(col.SpatialBBox))
		}
		if len(col.SpatialBBox[0]) != 4 || len(col.SpatialBBox[1]) != 6 {
			t.Fatalf("unexpected bbox dimensions: %v", col.SpatialBBox)
		}
		if col.SpatialBBox[1][2] != 120 || col.SpatialBBox[1][3] != -6 || col.SpatialBBox[1][5] != 190 {
			t.Fatalf("6D CRS84h bbox corrupted: %v", col.SpatialBBox[1])
		}
		if len(col.TemporalInterval) != 3 {
			t.Fatalf("expected 3 temporal intervals, got %d", len(col.TemporalInterval))
		}
		if col.TemporalInterval[0][0] == nil || *col.TemporalInterval[0][0] != "2020-01-01T00:00:00Z" || col.TemporalInterval[0][1] != nil {
			t.Fatalf("open end interval corrupted: %+v", col.TemporalInterval[0])
		}
		if col.TemporalInterval[1][0] != nil || col.TemporalInterval[1][1] == nil || *col.TemporalInterval[1][1] != "2026-12-31T23:59:59Z" {
			t.Fatalf("open start interval corrupted: %+v", col.TemporalInterval[1])
		}
		if col.TemporalInterval[2][0] != nil || col.TemporalInterval[2][1] != nil {
			t.Fatalf("fully open interval corrupted: %+v", col.TemporalInterval[2])
		}
		raw, err := json.Marshal(col)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `["2020-01-01T00:00:00Z",null]`) {
			t.Fatalf("open end null not preserved in JSON: %s", raw)
		}
	})

	t.Run("rejects invalid extent bbox lengths and null/underflow ordinates", func(t *testing.T) {
		badBodies := []struct {
			name string
			body string
		}{
			{name: "3 ordinates", body: `{"collections":[{"id":"a","extent":{"spatial":{"bbox":[[-7,37,-6]]}}}]}`},
			{name: "5 ordinates", body: `{"collections":[{"id":"a","extent":{"spatial":{"bbox":[[-7,37,-6,38,100]]}}}]}`},
			{name: "null ordinate", body: `{"collections":[{"id":"a","extent":{"spatial":{"bbox":[[null,37,-6,38]]}}}]}`},
			{name: "underflow ordinate", body: `{"collections":[{"id":"a","extent":{"spatial":{"bbox":[[1e-500,37,-6,38]]}}}]}`},
		}
		for _, tc := range badBodies {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := decodeCollections([]byte(tc.body)); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}
	})
}

func TestM01ExactDecimalBoundaryRejection(t *testing.T) {
	if _, _, err := ValidateSpainCoordDecimals([]byte("45.000000000000001"), []byte("-3.7")); err == nil {
		t.Fatal("expected exact decimal lat 45.000000000000001 to be rejected")
	}
	if _, _, err := ValidateSpainCoordDecimals([]byte("45.0"), []byte("-3.7")); err != nil {
		t.Fatalf("expected exact boundary lat 45.0 accepted, got %v", err)
	}
	if _, err := ValidateRadiusDecimal([]byte("1000.000000000000001")); err == nil {
		t.Fatal("expected exact decimal radius 1000.000000000000001 to be rejected")
	}
	if _, err := ValidateRadiusDecimal([]byte("1000")); err != nil {
		t.Fatalf("expected exact boundary radius 1000 accepted, got %v", err)
	}
}

func TestM10StreamingArrayCapStopsEarly(t *testing.T) {
	// Construct a ~1 MiB JSON FeatureCollection with 500,000 scalar entries in features[].
	var b strings.Builder
	b.Grow(1024 * 1024)
	b.WriteString(`{"type":"FeatureCollection","features":[`)
	for i := 0; i < 500000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('0')
	}
	b.WriteString(`]}`)
	payload := []byte(b.String())

	// decodeBoundedArray must reject at element 501 without allocating 500,000 elements.
	rawFeats := payload[strings.Index(b.String(), "[") : len(payload)-1]
	_, err := decodeBoundedArray(rawFeats, maxDecodedFeatures)
	if !errors.Is(err, errArrayLimitExceeded) {
		t.Fatalf("expected errArrayLimitExceeded, got %v", err)
	}

	// Full decodeFeatureCollection must also reject cleanly as UpstreamError.
	_, err = decodeFeatureCollection(payload)
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected UpstreamError, got %T: %v", err, err)
	}
}

func TestM02SameOriginRedirectPreservingQuerySucceeds(t *testing.T) {
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hops.Add(1) == 1 {
			http.Redirect(w, r, r.URL.Path+"/?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
	b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
	if _, err := c.FindParcels(context.Background(), ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 1}}); err != nil {
		t.Fatalf("expected safe same-origin redirect preserving query to succeed, got %v", err)
	}
	if hops.Load() != 2 {
		t.Fatalf("hops=%d, want 2", hops.Load())
	}
}

func TestM08ValidEmptyGeometriesDoNotInventSummaries(t *testing.T) {
	for _, raw := range []string{
		`{"type":"MultiPoint","coordinates":[]}`,
		`{"type":"LineString","coordinates":[]}`,
		`{"type":"MultiLineString","coordinates":[]}`,
		`{"type":"Polygon","coordinates":[]}`,
		`{"type":"MultiPolygon","coordinates":[]}`,
		`{"type":"GeometryCollection","geometries":[]}`,
	} {
		g, err := SummarizeGeometry(json.RawMessage(raw), false)
		if err != nil {
			t.Fatalf("empty geometry %s failed: %v", raw, err)
		}
		if g == nil || g.Centroid != nil || g.BBox != nil || g.VertexCount != nil {
			t.Fatalf("empty geometry %s invented summary fields: %+v", raw, g)
		}
	}
}
