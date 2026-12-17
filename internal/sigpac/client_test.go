package sigpac

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateLoopbackBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "localhost lowercase", raw: "http://localhost:8080/", want: "http://localhost:8080"},
		{name: "mixed-case LOCALHOST canonicalized", raw: "HTTP://LOCALHOST:9000", want: "http://localhost:9000"},
		{name: "ipv4 loopback", raw: "http://127.0.0.1:18080", want: "http://127.0.0.1:18080"},
		{name: "ipv6 loopback", raw: "https://[::1]:8443", want: "https://[::1]:8443"},
		{name: "empty fails closed", raw: "", wantErr: true},
		{name: "whitespace fails closed", raw: "   \t ", wantErr: true},
		{name: "non-loopback rejected", raw: "https://example.com", wantErr: true},
		{name: "userinfo rejected", raw: "http://user:pass@localhost:8080", wantErr: true},
		{name: "query rejected", raw: "http://localhost:8080?a=1", wantErr: true},
		{name: "force query rejected", raw: "http://localhost:8080?", wantErr: true},
		{name: "fragment rejected", raw: "http://localhost:8080#frag", wantErr: true},
		{name: "empty port rejected", raw: "http://localhost:", wantErr: true},
		{name: "unbracketed ipv6 rejected", raw: "http://::1:8080", wantErr: true},
		{name: "control char rejected", raw: "http://localhost:8080/\x00", wantErr: true},
		{name: "ftp scheme rejected", raw: "ftp://localhost:21", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateLoopbackBaseURL(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %q", tt.raw, got)
				}
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("expected ValidationError, got %T", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLoopbackOverrideIgnoresProxyEvenMixedCase(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"collections":[{"id":"recintos","title":"Recintos SIGPAC"}]}`))
	}))
	defer apiSrv.Close()

	u, err := url.Parse(apiSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	mixedURL := "http://LOCALHOST:" + u.Port()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	c := NewClient(WithBaseURL(mixedURL), WithRetryDelay(0))
	res, err := c.Collections(context.Background())
	if err != nil {
		t.Fatalf("Collections failed: %v", err)
	}
	if res.Count != 1 || res.Collections[0].ID != "recintos" {
		t.Fatalf("unexpected collections result: %+v", res)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("expected 0 proxy hits on loopback override, got %d", proxyHits.Load())
	}
}

func TestRedirectGuard(t *testing.T) {
	tests := []struct {
		name      string
		location  string
		wantBlock bool
	}{
		{name: "cross-host blocked", location: "http://evil.example.com/ogcapi/collections?f=json", wantBlock: true},
		{name: "cross-scheme blocked", location: "https://127.0.0.1:1/ogcapi/collections?f=json", wantBlock: true},
		{name: "credentials blocked", location: "http://user:pass@127.0.0.1:1/ogcapi/collections?f=json", wantBlock: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, tt.location, http.StatusFound)
			}))
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
			_, err := c.Collections(context.Background())
			if err == nil {
				t.Fatal("expected redirect error")
			}
			var ue *UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("expected UpstreamError, got %T: %v", err, err)
			}
			if strings.Contains(ue.Error(), "evil.example.com") || strings.Contains(ue.Error(), "user:pass") {
				t.Fatalf("error message leaked redirect target URL: %q", ue.Error())
			}
		})
	}
}

func TestHTTPStatusAndRetryPolicies(t *testing.T) {
	t.Run("429 classified immediately with zero retries", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.Collections(context.Background())
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt on 429, got %d", hits.Load())
		}
		var ue *UpstreamError
		if !errors.As(err, &ue) || !ue.Blocked || ue.StatusCode != 429 || ue.RetryAfter != "12" {
			t.Fatalf("unexpected error on 429: %+v", err)
		}
	})

	t.Run("403 classified immediately with zero retries", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.Collections(context.Background())
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt on 403, got %d", hits.Load())
		}
		var ue *UpstreamError
		if !errors.As(err, &ue) || !ue.Blocked || ue.StatusCode != 403 {
			t.Fatalf("unexpected error on 403: %+v", err)
		}
	})

	t.Run("503 retries once when Retry-After <= 5s", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"collections":[{"id":"recintos"}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		res, err := c.Collections(context.Background())
		if err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if hits.Load() != 2 || res.Count != 1 {
			t.Fatalf("hits=%d count=%d", hits.Load(), res.Count)
		}
	})

	t.Run("503 fails closed without retry when Retry-After > 5s", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.Collections(context.Background())
		if hits.Load() != 1 {
			t.Fatalf("expected 1 attempt on Retry-After=60, got %d", hits.Load())
		}
		var ue *UpstreamError
		if !errors.As(err, &ue) || ue.StatusCode != 503 || ue.RetryAfter != "60" {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("duplicate JSON keys rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"collections":[],"collections":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		_, err := c.Collections(context.Background())
		var ue *UpstreamError
		if !errors.As(err, &ue) || !strings.Contains(ue.Error(), "duplicate") {
			t.Fatalf("expected duplicate-key UpstreamError, got %v", err)
		}
	})
}

func TestSpatialValidationAndSwappedCoordHints(t *testing.T) {
	t.Run("swapped lat/lon emits helpful hint", func(t *testing.T) {
		err := ValidateSpainCoords(-3.7038, 40.4168)
		if err == nil {
			t.Fatal("expected ValidationError for swapped coords")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "swap") {
			t.Fatalf("expected swapped-coordinate hint, got %q", err.Error())
		}
	})

	t.Run("swapped bbox emits helpful hint", func(t *testing.T) {
		_, err := ParseBBoxString("40.40,-3.71,40.41,-3.70")
		if err == nil {
			t.Fatal("expected ValidationError for swapped bbox")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "swap") {
			t.Fatalf("expected swapped-bbox hint, got %q", err.Error())
		}
	})

	t.Run("excessive bbox span rejected", func(t *testing.T) {
		_, err := ParseBBoxString("-4.0,40.0,-3.5,40.5")
		if err == nil || !strings.Contains(err.Error(), "0.05") {
			t.Fatalf("expected max span ValidationError, got %v", err)
		}
	})

	t.Run("radius out of bounds rejected", func(t *testing.T) {
		if _, err := BBoxFromPointRadius(40.4168, -3.7038, 1500); err == nil {
			t.Fatal("expected error for radius 1500m")
		}
		if _, err := BBoxFromPointRadius(40.4168, -3.7038, 0); err == nil {
			t.Fatal("expected error for radius 0m")
		}
	})

	t.Run("valid Canary Islands point succeeds", func(t *testing.T) {
		b, err := BBoxFromPointRadius(28.4682, -16.2546, 200)
		if err != nil {
			t.Fatalf("unexpected error for Canary Islands point: %v", err)
		}
		if b.MinLon >= b.MaxLon || b.MinLat >= b.MaxLat {
			t.Fatalf("invalid generated bbox: %+v", b)
		}
	})
}

func TestGeoJSONNormalizationAndDataHonesty(t *testing.T) {
	t.Run("omits raw coordinates by default, preserves nullable fields, warns on truncation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ua := r.Header.Get("User-Agent"); !strings.HasPrefix(ua, "sigpac-cli/") {
				t.Errorf("unexpected User-Agent: %q", ua)
			}
			_, _ = w.Write([]byte(`{
				"type": "FeatureCollection",
				"numberMatched": 25,
				"numberReturned": 1,
				"timeStamp": "2026-12-17T19:00:00Z",
				"features": [{
					"type": "Feature",
					"id": 1112659119,
					"geometry": {
						"type": "Polygon",
						"coordinates": [[[-3.79, 37.77], [-3.78, 37.77], [-3.78, 37.78], [-3.79, 37.78], [-3.79, 37.77]]]
					},
					"properties": {
						"dn_pk": 1112659119,
						"provincia": 23,
						"municipio": 900,
						"agregado": 0,
						"zona": 0,
						"poligono": 17,
						"parcela": 67,
						"recinto": 2,
						"pendiente_media": null,
						"altitud": "bad-string"
					}
				}]
			}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		res, err := c.FindParcels(context.Background(), ParcelQuery{
			SpatialQuery: SpatialQuery{BBox: &b, Limit: 1},
		})
		if err != nil {
			t.Fatalf("FindParcels failed: %v", err)
		}
		if !res.Truncated || len(res.Warnings) == 0 {
			t.Fatalf("expected truncation warning, got truncated=%v warnings=%v", res.Truncated, res.Warnings)
		}
		if res.NumberMatched == nil || *res.NumberMatched != 25 {
			t.Fatalf("expected number_matched=25, got %v", res.NumberMatched)
		}
		if len(res.Parcels) != 1 {
			t.Fatalf("expected 1 parcel, got %d", len(res.Parcels))
		}
		p := res.Parcels[0]
		if p.SIGPACRef != "23:900:0:0:17:67:2" {
			t.Fatalf("unexpected sigpac_ref: %q", p.SIGPACRef)
		}
		if p.PendienteMedia != nil {
			t.Fatalf("expected nil pendiente_media for JSON null, got %v", *p.PendienteMedia)
		}
		if p.Altitud != nil {
			t.Fatalf("expected nil altitud for malformed value, got %v", *p.Altitud)
		}
		if len(p.Warnings) == 0 {
			t.Fatalf("expected feature warning for unparseable altitud")
		}
		if p.Geometry == nil || p.Geometry.Type != "Polygon" || p.Geometry.Centroid == nil || p.Geometry.BBox == nil {
			t.Fatalf("unexpected geometry summary: %+v", p.Geometry)
		}
		if len(p.Geometry.Raw) != 0 {
			t.Fatalf("raw geometry should be omitted by default")
		}
	})

	t.Run("includes raw geometry when requested and omits number_matched when absent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("filter") != "dn_pk=233788127" {
				t.Errorf("unexpected query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"type": "FeatureCollection",
				"features": [{
					"type": "Feature",
					"id": 233788127,
					"geometry": {"type": "Point", "coordinates": [-4.72, 41.65]},
					"properties": {"dn_pk": 233788127, "provincia": 47, "municipio": 900}
				}]
			}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		id := int64(233788127)
		res, err := c.FindParcels(context.Background(), ParcelQuery{
			DNPK:         &id,
			SpatialQuery: SpatialQuery{IncludeGeometry: true},
		})
		if err != nil {
			t.Fatalf("FindParcels by dn_pk failed: %v", err)
		}
		if res.NumberMatched != nil || res.NumberReturned != nil {
			t.Fatalf("expected nil counts when omitted upstream, got matched=%v returned=%v", res.NumberMatched, res.NumberReturned)
		}
		rawJSON, _ := json.Marshal(res)
		if strings.Contains(string(rawJSON), `"number_matched"`) {
			t.Fatalf("omitted numberMatched must not serialize in JSON: %s", rawJSON)
		}
		if res.Parcels[0].Geometry == nil || len(res.Parcels[0].Geometry.Raw) == 0 {
			t.Fatalf("expected raw geometry when IncludeGeometry=true")
		}
		if res.Parcels[0].SIGPACRef != "" {
			t.Fatalf("partial cadastral keys must not fabricate sigpac_ref, got %q", res.Parcels[0].SIGPACRef)
		}
	})

	t.Run("dn_pk not found returns NotFoundError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		id := int64(999999999)
		_, err := c.FindParcels(context.Background(), ParcelQuery{DNPK: &id})
		var nf *NotFoundError
		if !errors.As(err, &nf) {
			t.Fatalf("expected NotFoundError, got %v", err)
		}
	})

	t.Run("landscape kind=all combines layers honestly and omits aggregate matched if any layer lacks it", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, LayerLandscapeArea):
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Polygon","coordinates":[[[-3.79,37.77],[-3.78,37.77],[-3.78,37.78],[-3.79,37.77]]]},"properties":{"dn_pk":1,"tipo_elemento":"IS"}}]}`))
			case strings.Contains(r.URL.Path, LayerLandscapeLine):
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberReturned":1,"features":[{"type":"Feature","id":2,"geometry":{"type":"LineString","coordinates":[[-3.79,37.77],[-3.78,37.78]]},"properties":{"dn_pk":2,"tipo_elemento":"MU"}}]}`))
			case strings.Contains(r.URL.Path, LayerLandscapePoint):
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		res, err := c.FindLandscape(context.Background(), "all", SpatialQuery{BBox: &b, Limit: 5})
		if err != nil {
			t.Fatalf("FindLandscape failed: %v", err)
		}
		if res.Count != 2 || len(res.PerLayer) != 3 {
			t.Fatalf("unexpected landscape result: count=%d perLayer=%d", res.Count, len(res.PerLayer))
		}
		if res.NumberMatched != nil {
			t.Fatalf("expected nil aggregate number_matched when one layer omitted it, got %d", *res.NumberMatched)
		}
	})

	t.Run("count by province sends single provincia CQL filter with limit=1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("filter") != "provincia=28" || q.Get("limit") != "1" || q.Get("f") != "json" {
				t.Errorf("unexpected count query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":819959,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.70,40.41]},"properties":{"dn_pk":1,"provincia":28}}]}`))
		}))
		defer srv.Close()

		c := NewClient(WithBaseURL(srv.URL), WithRetryDelay(0))
		prov := 28
		res, err := c.CountFeatures(context.Background(), CountQuery{Layer: LayerRecintos, Province: &prov})
		if err != nil {
			t.Fatalf("CountFeatures failed: %v", err)
		}
		if res.NumberMatched == nil || *res.NumberMatched != 819959 {
			t.Fatalf("unexpected count: %+v", res)
		}
	})
}

func TestSummarizeGeometryAllTypesAndEdgeCases(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantType  string
		wantNil   bool
		wantErr   bool
		wantVerts int
	}{
		{name: "null geometry", raw: `null`, wantNil: true},
		{name: "Point", raw: `{"type":"Point","coordinates":[-3.7,40.4]}`, wantType: "Point", wantVerts: 1},
		{name: "MultiPoint", raw: `{"type":"MultiPoint","coordinates":[[-3.7,40.4],[-3.6,40.5]]}`, wantType: "MultiPoint", wantVerts: 2},
		{name: "LineString", raw: `{"type":"LineString","coordinates":[[-3.7,40.4],[-3.6,40.4]]}`, wantType: "LineString", wantVerts: 2},
		{name: "MultiLineString", raw: `{"type":"MultiLineString","coordinates":[[[-3.7,40.4],[-3.6,40.4]],[[-3.6,40.4],[-3.6,40.5]]]}`, wantType: "MultiLineString", wantVerts: 4},
		{name: "MultiPolygon", raw: `{"type":"MultiPolygon","coordinates":[[[[-3.79,37.77],[-3.78,37.77],[-3.78,37.78],[-3.79,37.78],[-3.79,37.77]]]]}`, wantType: "MultiPolygon", wantVerts: 5},
		{name: "GeometryCollection", raw: `{"type":"GeometryCollection","geometries":[{"type":"Point","coordinates":[-3.7,40.4]},{"type":"Point","coordinates":[-3.6,40.5]}]}`, wantType: "GeometryCollection"},
		{name: "unsupported type rejected", raw: `{"type":"Circle","coordinates":[-3.7,40.4]}`, wantErr: true},
		{name: "out of WGS84 range rejected", raw: `{"type":"Point","coordinates":[200,40.4]}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SummarizeGeometry(json.RawMessage(tt.raw), false)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got.Type != tt.wantType || got.Centroid == nil || got.BBox == nil {
				t.Fatalf("unexpected summary: %+v", got)
			}
			if tt.wantVerts > 0 && (got.VertexCount == nil || *got.VertexCount != tt.wantVerts) {
				t.Fatalf("vertex_count=%v want %d", got.VertexCount, tt.wantVerts)
			}
		})
	}
}

func TestUnpairedSurrogateAndParseExactNumbers(t *testing.T) {
	if !HasUnpairedSurrogateEscape([]byte(`{"a":"\uD800"}`)) {
		t.Fatal("expected lone high surrogate detected")
	}
	if !HasUnpairedSurrogateEscape([]byte(`{"a":"\uDC00"}`)) {
		t.Fatal("expected lone low surrogate detected")
	}
	if HasUnpairedSurrogateEscape([]byte(`{"a":"\uD83D\uDE00"}`)) {
		t.Fatal("valid surrogate pair falsely flagged")
	}
	if HasUnpairedSurrogateEscape([]byte(`{"a":"\\uD800"}`)) {
		t.Fatal("escaped backslash before uD800 falsely flagged")
	}
	if v, err := ParseExactJSONInt64([]byte("1e2")); err != nil || v != 100 {
		t.Fatalf("ParseExactJSONInt64(1e2) = %d, %v", v, err)
	}
	if _, err := ParseExactJSONInt64([]byte("1.5")); err == nil {
		t.Fatal("expected error for non-integer 1.5")
	}
	if _, err := ParseExactJSONFloat64([]byte("1e-500")); err == nil {
		t.Fatal("expected error for exponent out of supported range")
	}
}

func TestLiveSIGPAC(t *testing.T) {
	if os.Getenv("SIGPAC_LIVE") != "1" {
		t.Skip("set SIGPAC_LIVE=1 to run live tests against https://sigpac-hubcloud.es/ogcapi")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	c := NewClient()

	t.Run("collections", func(t *testing.T) {
		res, err := c.Collections(ctx)
		if err != nil {
			t.Fatalf("live Collections failed: %v", err)
		}
		if res.Count < 5 {
			t.Fatalf("expected >= 5 collections, got %d", res.Count)
		}
	})

	t.Run("parcel by bbox and dn_pk", func(t *testing.T) {
		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		res, err := c.FindParcels(ctx, ParcelQuery{SpatialQuery: SpatialQuery{BBox: &b, Limit: 2}})
		if err != nil {
			t.Fatalf("live FindParcels bbox failed: %v", err)
		}
		if res.Count == 0 || res.Parcels[0].DNPK == nil {
			t.Fatalf("expected at least 1 parcel with dn_pk, got %+v", res)
		}
		id := *res.Parcels[0].DNPK
		byID, err := c.FindParcels(ctx, ParcelQuery{DNPK: &id})
		if err != nil {
			t.Fatalf("live FindParcels dn_pk=%d failed: %v", id, err)
		}
		if byID.Count != 1 || byID.Parcels[0].DNPK == nil || *byID.Parcels[0].DNPK != id {
			t.Fatalf("unexpected dn_pk result: %+v", byID)
		}
	})

	t.Run("crops by bbox", func(t *testing.T) {
		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		res, err := c.FindCrops(ctx, SpatialQuery{BBox: &b, Limit: 2})
		if err != nil {
			t.Fatalf("live FindCrops bbox failed: %v", err)
		}
		if res.Count == 0 {
			t.Fatalf("expected >= 1 crop in Jaen rural bbox, got %+v", res)
		}
	})

	t.Run("landscape by bbox", func(t *testing.T) {
		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		res, err := c.FindLandscape(ctx, "all", SpatialQuery{BBox: &b, Limit: 2})
		if err != nil {
			t.Fatalf("live FindLandscape failed: %v", err)
		}
		if len(res.PerLayer) != 3 {
			t.Fatalf("expected 3 per-layer summaries, got %d", len(res.PerLayer))
		}
	})

	t.Run("count recintos province 28 and cultivo_declarado bbox", func(t *testing.T) {
		prov := 28
		res, err := c.CountFeatures(ctx, CountQuery{Layer: LayerRecintos, Province: &prov})
		if err != nil {
			t.Fatalf("live CountFeatures province=28 failed: %v", err)
		}
		if res.NumberMatched == nil || *res.NumberMatched <= 0 {
			t.Fatalf("expected positive recintos count in Madrid (28), got %+v", res)
		}

		b := BBox{MinLon: -3.79, MinLat: 37.77, MaxLon: -3.78, MaxLat: 37.78}
		cropCount, err := c.CountFeatures(ctx, CountQuery{Layer: LayerCultivoDeclarado, BBox: &b})
		if err != nil {
			t.Fatalf("live CountFeatures cultivo_declarado bbox failed: %v", err)
		}
		if cropCount.NumberMatched == nil || *cropCount.NumberMatched <= 0 {
			t.Fatalf("expected positive crop count in bbox, got %+v", cropCount)
		}
	})
}
