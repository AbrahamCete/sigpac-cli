package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

func TestM01CLIDecimalBoundaryRejection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))

	cases := [][]string{
		{"parcel", "--lat", "45.000000000000001", "--lon", "-3.7"},
		{"parcel", "--lat", "40.0", "--lon", "-3.7", "--radius-m", "1000.000000000000001"},
		{"count", "--layer", "recintos", "--lat", "45.000000000000001", "--lon", "-3.7"},
		{"count", "--layer", "recintos", "--lat", "40.0", "--lon", "-3.7", "--radius-m", "1000.000000000000001"},
	}
	for _, args := range cases {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), args); code != ExitUsage {
			t.Fatalf("args %v: expected exit 2, got %d (stderr=%q)", args, code, errBuf.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for over-boundary decimals, got %d", hits.Load())
	}
}

func TestM06HumanEmptyPageWordingAllRenderers(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	off25 := 25

	t.Run("parcels", func(t *testing.T) {
		// Nonzero offset + positive matched must NOT say area is empty.
		var buf bytes.Buffer
		err := renderParcelsHuman(&buf, &sigpac.ParcelSearchResult{
			Layer:         sigpac.LayerRecintos,
			Query:         sigpac.QuerySummary{Mode: "bbox", Offset: &off25},
			NumberMatched: intPtr(25),
			Count:         0,
			Attribution:   sigpac.Attribution,
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "No agricultural enclosures found in the requested area") {
			t.Fatalf("falsely claimed populated area is empty: %q", buf.String())
		}
		if !strings.Contains(strings.ToLower(buf.String()), "this page") {
			t.Fatalf("expected page-scoped wording, got %q", buf.String())
		}

		// Unknown matched (nil) must NOT claim area is empty.
		buf.Reset()
		err = renderParcelsHuman(&buf, &sigpac.ParcelSearchResult{
			Layer:         sigpac.LayerRecintos,
			Query:         sigpac.QuerySummary{Mode: "bbox"},
			NumberMatched: nil,
			Count:         0,
			Attribution:   sigpac.Attribution,
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "No agricultural enclosures found in the requested area") {
			t.Fatalf("unknown matched should not claim area is empty: %q", buf.String())
		}

		// Established zero matched at offset 0 SHOULD say area is empty.
		buf.Reset()
		err = renderParcelsHuman(&buf, &sigpac.ParcelSearchResult{
			Layer:         sigpac.LayerRecintos,
			Query:         sigpac.QuerySummary{Mode: "bbox"},
			NumberMatched: intPtr(0),
			Count:         0,
			Attribution:   sigpac.Attribution,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "No agricultural enclosures found in the requested area") {
			t.Fatalf("expected area-empty wording for matched=0, got %q", buf.String())
		}
	})

	t.Run("crops", func(t *testing.T) {
		var buf bytes.Buffer
		_ = renderCropsHuman(&buf, &sigpac.CropSearchResult{
			Layer:         sigpac.LayerCultivoDeclarado,
			Query:         sigpac.QuerySummary{Mode: "bbox", Offset: &off25},
			NumberMatched: intPtr(25),
			Attribution:   sigpac.Attribution,
		})
		if strings.Contains(buf.String(), "No declared crops found in the requested area") {
			t.Fatalf("falsely claimed populated crops area is empty: %q", buf.String())
		}
	})

	t.Run("landscape", func(t *testing.T) {
		var buf bytes.Buffer
		_ = renderLandscapeHuman(&buf, &sigpac.LandscapeSearchResult{
			Kind:          "all",
			Query:         sigpac.QuerySummary{Mode: "bbox", Offset: &off25},
			NumberMatched: intPtr(10),
			Attribution:   sigpac.Attribution,
		})
		if strings.Contains(buf.String(), "No landscape elements found in the requested area") {
			t.Fatalf("falsely claimed populated landscape area is empty: %q", buf.String())
		}
	})
}

func TestL06RepeatedCLIFlagsRejected(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))

	cases := [][]string{
		{"count", "--layer", "recintos", "--province", "53", "-province=28"},
		{"parcel", "--lat", "37.775", "--lon", "-3.785", "--limit", "999", "--limit", "5"},
		{"count", "--layer", "recintos", "--province", "28\x07", "--province", "28"},
		{"collections", "--human", "-human"},
	}
	for _, args := range cases {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), args); code != ExitUsage {
			t.Fatalf("args %v: expected exit 2 for duplicate flag, got %d (stderr=%q)", args, code, errBuf.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits for duplicate flags, got %d", hits.Load())
	}
}

func TestL07HumanTablesDisplayFeatureWarnings(t *testing.T) {
	id := int64(10)
	t.Run("parcel feature warnings rendered and sanitized", func(t *testing.T) {
		var buf bytes.Buffer
		err := renderParcelsHuman(&buf, &sigpac.ParcelSearchResult{
			Layer: sigpac.LayerRecintos,
			Count: 1,
			Parcels: []sigpac.ParcelFeature{
				{
					DNPK:     &id,
					Warnings: []string{"property \"altitud\" had unparseable numeric value", "geometry omitted: \x1b[31mbad"},
				},
			},
			Attribution: sigpac.Attribution,
		})
		if err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		if !strings.Contains(out, "altitud") || !strings.Contains(out, "geometry omitted: bad") {
			t.Fatalf("expected feature warnings in parcel human output, got %q", out)
		}
		if strings.Contains(out, "\x1b") {
			t.Fatalf("ANSI escape leaked into parcel human warning: %q", out)
		}
	})

	t.Run("crop and landscape feature warnings rendered", func(t *testing.T) {
		var cb, lb bytes.Buffer
		_ = renderCropsHuman(&cb, &sigpac.CropSearchResult{
			Layer: sigpac.LayerCultivoDeclarado,
			Count: 1,
			Crops: []sigpac.CropFeature{{DNPK: &id, Warnings: []string{"crop attr bad"}}},
		})
		if !strings.Contains(cb.String(), "crop attr bad") {
			t.Fatalf("missing crop feature warning: %q", cb.String())
		}
		_ = renderLandscapeHuman(&lb, &sigpac.LandscapeSearchResult{
			Kind:     "area",
			Count:    1,
			Elements: []sigpac.LandscapeFeature{{Kind: "area", DNPK: &id, Warnings: []string{"landscape attr bad"}}},
		})
		if !strings.Contains(lb.String(), "landscape attr bad") {
			t.Fatalf("missing landscape feature warning: %q", lb.String())
		}
	})
}

func TestL08IncludeGeometryHumanRejectedAndHelpAccurate(t *testing.T) {
	client := sigpac.NewClient(sigpac.WithRetryDelay(0))
	for _, args := range [][]string{
		{"parcel", "--dn-pk", "10", "--include-geometry", "--human"},
		{"crops", "--bbox", "-3.79,37.77,-3.78,37.78", "--include-geometry", "--human"},
		{"landscape", "--bbox", "-3.79,37.77,-3.78,37.78", "--include-geometry", "--human"},
	} {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), args); code != ExitUsage {
			t.Fatalf("args %v: expected exit 2 for --include-geometry + --human, got %d (stderr=%q)", args, code, errBuf.String())
		}
	}

	var helpOut, helpErr bytes.Buffer
	app := &App{Stdout: &helpOut, Stderr: &helpErr}
	if code := app.Run(context.Background(), []string{"help", "parcel"}); code != ExitOK {
		t.Fatalf("help parcel failed: %d", code)
	}
	if !strings.Contains(strings.ToLower(helpOut.String()), "json") {
		t.Fatalf("parcel help should clarify JSON-only --include-geometry: %q", helpOut.String())
	}
}

type blockingWriter struct {
	started chan struct{}
	unblock chan struct{}
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.unblock
	return len(p), nil
}

func TestM14BlockedStdoutRespondsToContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"collections":[{"id":"recintos","title":"Recintos"}]}`))
	}))
	defer srv.Close()

	bw := &blockingWriter{
		started: make(chan struct{}, 1),
		unblock: make(chan struct{}),
	}
	defer close(bw.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errBuf bytes.Buffer
	app := &App{
		Client: sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0)),
		Stdout: bw,
		Stderr: &errBuf,
	}

	done := make(chan int, 1)
	go func() {
		done <- app.Run(ctx, []string{"collections"})
	}()

	select {
	case <-bw.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stdout write to start")
	}

	cancel()

	select {
	case code := <-done:
		if code != ExitUpstream {
			t.Fatalf("expected exit 1 on canceled blocked stdout, got %d (stderr=%q)", code, errBuf.String())
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("CLI blocked on stdout after context cancellation")
	}
}
