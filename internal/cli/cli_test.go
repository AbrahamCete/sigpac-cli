package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated broken pipe")
}

func TestVersionAndHelp(t *testing.T) {
	t.Run("version json default", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Version: "0.1.0", Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"version"})
		if code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
		}
		var m map[string]string
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("invalid json: %v (%q)", err, out.String())
		}
		if m["name"] != "sigpac-cli" || m["version"] != "0.1.0" {
			t.Fatalf("unexpected version json: %+v", m)
		}
	})

	t.Run("version human", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Version: "0.1.0\x1b[31m", Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"version", "--human"})
		if code != ExitOK {
			t.Fatalf("exit=%d", code)
		}
		if strings.Contains(out.String(), "\x1b") || !strings.Contains(out.String(), "sigpac-cli 0.1.0") {
			t.Fatalf("unexpected human version output: %q", out.String())
		}
	})

	t.Run("help topics valid and invalid", func(t *testing.T) {
		for _, topic := range []string{"collections", "parcel", "crops", "landscape", "count", "mcp", "version", "help"} {
			var out, errBuf bytes.Buffer
			app := &App{Stdout: &out, Stderr: &errBuf}
			if code := app.Run(context.Background(), []string{"help", topic}); code != ExitOK {
				t.Fatalf("help %s failed: exit=%d stderr=%q", topic, code, errBuf.String())
			}
		}
		var out, errBuf bytes.Buffer
		app := &App{Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), []string{"help", "nope"}); code != ExitUsage {
			t.Fatalf("expected exit 2 for unknown help topic, got %d", code)
		}
	})

	t.Run("stdout write failure returns exit 1", func(t *testing.T) {
		var errBuf bytes.Buffer
		app := &App{Version: "0.1.0", Stdout: failingWriter{}, Stderr: &errBuf}
		if code := app.Run(context.Background(), []string{"version"}); code != ExitUpstream {
			t.Fatalf("expected exit 1 on stdout error, got %d", code)
		}
		if strings.TrimSpace(errBuf.String()) == "" {
			t.Fatal("expected stderr error message on stdout write failure")
		}
	})
}

func TestStrictFlagParsingAndNegativeCoords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/collections"):
			_, _ = w.Write([]byte(`{"collections":[{"id":"recintos","title":"Recintos \u001b[31mSIGPAC\u202e"}]}`))
		case strings.Contains(r.URL.Path, "/recintos/items"):
			flt := r.URL.Query().Get("filter")
			if flt == "dn_pk=404" {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
				return
			}
			prov := "23"
			if strings.HasPrefix(flt, "provincia=") {
				prov = strings.TrimPrefix(flt, "provincia=")
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":10,"geometry":{"type":"Point","coordinates":[-3.785,37.775]},"properties":{"dn_pk":10,"provincia":` + prov + `,"municipio":900,"agregado":0,"zona":0,"poligono":1,"parcela":2,"recinto":3,"pendiente_media":5.5,"altitud":450}}]}`))
		case strings.Contains(r.URL.Path, "/cultivo_declarado/items"):
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":20,"geometry":{"type":"Point","coordinates":[-3.785,37.775]},"properties":{"dn_pk":20,"provincia":23,"municipio":900,"parc_producto":101,"parc_sistexp":"S","parc_supcult":19000,"exp_num":"0100"}}]}`))
		case strings.Contains(r.URL.Path, "/elementos_paisaje_"):
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))

	t.Run("parcel accepts negative lon and bbox without equals", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"parcel", "--lat", "37.775", "--lon", "-3.785", "--radius-m", "150"})
		if code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), `"sigpac_ref": "23:900:0:0:1:2:3"`) {
			t.Fatalf("unexpected parcel output: %s", out.String())
		}

		out.Reset()
		errBuf.Reset()
		code = app.Run(context.Background(), []string{"crops", "--bbox", "-3.79,37.77,-3.78,37.78", "--human"})
		if code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "SIGPAC Declared Crops") {
			t.Fatalf("unexpected crops human output: %q", out.String())
		}
	})

	t.Run("human output strips ANSI and BiDi controls", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		code := app.Run(context.Background(), []string{"collections", "--human"})
		if code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, errBuf.String())
		}
		if strings.Contains(out.String(), "\x1b") || strings.ContainsRune(out.String(), '\u202e') {
			t.Fatalf("control chars leaked in human output: %q", out.String())
		}
	})

	t.Run("count accepts zero-padded INE province 08 and rejects 010/0/53", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), []string{"count", "--layer", "recintos", "--province", "08"}); code != ExitOK {
			t.Fatalf("expected 08 accepted, got exit=%d stderr=%q", code, errBuf.String())
		}
		for _, bad := range []string{"010", "0", "53", "abc"} {
			out.Reset()
			errBuf.Reset()
			if code := app.Run(context.Background(), []string{"count", "--layer", "recintos", "--province", bad}); code != ExitUsage {
				t.Fatalf("expected exit 2 for --province %q, got %d", bad, code)
			}
		}
	})

	t.Run("parcel dn-pk not found exits 3", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
		if code := app.Run(context.Background(), []string{"parcel", "--dn-pk", "404"}); code != ExitNotFound {
			t.Fatalf("expected exit 3, got %d (stderr=%q)", code, errBuf.String())
		}
	})

	t.Run("human renderers for parcel, landscape, and count succeed", func(t *testing.T) {
		for _, args := range [][]string{
			{"parcel", "--dn-pk", "10", "--human"},
			{"landscape", "--kind", "all", "--lat", "37.775", "--lon", "-3.785", "--human"},
			{"count", "--layer", "recintos", "--province", "28", "--human"},
			{"count", "--layer", "recintos", "--bbox", "-3.79,37.77,-3.78,37.78", "--human"},
		} {
			var out, errBuf bytes.Buffer
			app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
			if code := app.Run(context.Background(), args); code != ExitOK {
				t.Fatalf("args %v: exit=%d stderr=%q", args, code, errBuf.String())
			}
			if !strings.Contains(out.String(), "CC-BY 4.0") {
				t.Fatalf("args %v: missing CC-BY 4.0 attribution in human output: %q", args, out.String())
			}
		}
	})

	t.Run("leading zeros on limit and empty flag values rejected with exit 2", func(t *testing.T) {
		badCases := [][]string{
			{"parcel", "--lat", "37.775", "--lon", "-3.785", "--limit", "010"},
			{"parcel", "--dn-pk", "10", "--limit", "5"},
			{"parcel", "--dn-pk="},
			{"parcel", "--lat", "37.775", "--lon", "--human"},
			{"landscape", "--kind", "invalid", "--lat", "37.775", "--lon", "-3.785"},
			{"mcp", "extra"},
		}
		for _, args := range badCases {
			var out, errBuf bytes.Buffer
			app := &App{Client: client, Stdout: &out, Stderr: &errBuf}
			if code := app.Run(context.Background(), args); code != ExitUsage {
				t.Fatalf("args %v: expected exit 2, got %d (stderr=%q)", args, code, errBuf.String())
			}
		}
	})
}
