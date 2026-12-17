package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

func initFrame(id any) string {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0.0"},
		},
	})
	return string(b) + "\n"
}

func parseResponses(t *testing.T, out string) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if strings.TrimSpace(out) == "" {
		return nil
	}
	res := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("failed to decode response line %q: %v", line, err)
		}
		res = append(res, m)
	}
	return res
}

func TestMCPHandshakeToolsListAndAllFiveTools(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case strings.HasSuffix(r.URL.Path, "/collections"):
			_, _ = w.Write([]byte(`{"collections":[{"id":"recintos","title":"Recintos SIGPAC"}]}`))
		case strings.Contains(r.URL.Path, "/recintos/items"):
			flt := r.URL.Query().Get("filter")
			if flt == "dn_pk=999" {
				_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
				return
			}
			prov := "23"
			if strings.HasPrefix(flt, "provincia=") {
				prov = strings.TrimPrefix(flt, "provincia=")
			}
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":10,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.785,37.775]},"properties":{"dn_pk":1,"provincia":` + prov + `,"municipio":900}}]}`))
		case strings.Contains(r.URL.Path, "/cultivo_declarado/items"):
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":3,"numberReturned":1,"features":[{"type":"Feature","id":2,"geometry":{"type":"Point","coordinates":[-3.785,37.775]},"properties":{"dn_pk":2,"parc_producto":101,"parc_sistexp":"S"}}]}`))
		case strings.Contains(r.URL.Path, "/elementos_paisaje_"):
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":3,"geometry":{"type":"Point","coordinates":[-3.785,37.775]},"properties":{"dn_pk":3,"tipo_elemento":"AP"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`, // pre-init rejected
		initFrame(1),
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"bbox":[-3.79,37.77,-3.78,37.78],"limit":1}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sigpac_find_crops","arguments":{"lat":37.775,"lon":-3.785,"radius_m":200}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sigpac_find_landscape","arguments":{"kind":"punto","lat":37.775,"lon":-3.785}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"sigpac_count_features","arguments":{"layer":"recintos","province":28}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":999}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"lat":-3.785,"lon":37.775}}}`, // swapped coords -> -32602
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}

	resps := parseResponses(t, out.String())
	if len(resps) != 11 {
		t.Fatalf("expected 11 responses, got %d:\n%s", len(resps), out.String())
	}

	byID := map[int]map[string]any{}
	for _, r := range resps {
		id := int(r["id"].(float64))
		byID[id] = r
	}

	if byID[0]["error"] == nil {
		t.Fatal("expected pre-init tools/list error")
	}
	if byID[2]["result"] == nil {
		t.Fatal("expected ping result")
	}

	// Verify all 5 tools and read-only annotations.
	tools := byID[3]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(tools))
	}
	wantTools := map[string]bool{
		"sigpac_list_collections": true,
		"sigpac_find_parcels":     true,
		"sigpac_find_crops":       true,
		"sigpac_find_landscape":   true,
		"sigpac_count_features":   true,
	}
	for _, rawTool := range tools {
		tm := rawTool.(map[string]any)
		name := tm["name"].(string)
		if !wantTools[name] {
			t.Fatalf("unexpected tool name %q", name)
		}
		ann := tm["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false || ann["idempotentHint"] != true || ann["openWorldHint"] != true {
			t.Fatalf("unexpected annotations on %s: %+v", name, ann)
		}
	}

	// Verify tool successes (IDs 4..8).
	for _, id := range []int{4, 5, 6, 7, 8} {
		res, ok := byID[id]["result"].(map[string]any)
		if !ok {
			t.Fatalf("id %d expected result, got %+v", id, byID[id])
		}
		if res["isError"] == true {
			t.Fatalf("id %d unexpected isError: %+v", id, res)
		}
	}

	// ID 9: not_found -> isError: true.
	res9 := byID[9]["result"].(map[string]any)
	if res9["isError"] != true {
		t.Fatalf("expected isError:true for dn_pk not found, got %+v", res9)
	}

	// ID 10: swapped coords -> JSON-RPC -32602.
	err10 := byID[10]["error"].(map[string]any)
	if int(err10["code"].(float64)) != -32602 {
		t.Fatalf("expected -32602 for swapped coords, got %+v", err10)
	}
}

func TestMCPHardeningDuplicateKeysIDCollisionTimeoutAndCancellation(t *testing.T) {
	t.Run("duplicate keys rejected at top-level and nested params", func(t *testing.T) {
		input := strings.Join([]string{
			initFrame(1),
			`{"jsonrpc":"2.0","jsonrpc":"2.0","id":2,"method":"ping"}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":1,"dn_pk":2}}}`,
		}, "\n") + "\n"

		var out bytes.Buffer
		if err := ServeStdio(context.Background(), sigpac.NewClient(), "0.1.0", strings.NewReader(input), &out); err != nil {
			t.Fatalf("ServeStdio error: %v", err)
		}
		resps := parseResponses(t, out.String())
		if len(resps) != 3 {
			t.Fatalf("expected 3 responses, got %d", len(resps))
		}
		if resps[1]["error"] == nil || resps[2]["error"] == nil {
			t.Fatalf("expected errors for duplicate keys: %+v", resps)
		}
	})

	t.Run("active in-flight ID collision and client cancellation suppression", func(t *testing.T) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{"collections":[]}`))
		}))
		defer srv.Close()
		defer close(release)

		pr, pw := io.Pipe()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- serveStdio(context.Background(), sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0)), "0.1.0", pr, &out, serveOptions{
				toolTimeout:          5 * time.Second,
				eofDrainTimeout:      2 * time.Second,
				writeShutdownTimeout: 100 * time.Millisecond,
			})
		}()

		_, _ = io.WriteString(pw, initFrame(1))
		_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}`+"\n")
		<-started

		// Duplicate in-flight numeric ID spelled as 42.0 must collide with 42.
		_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","id":42.0,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}`+"\n")
		// Cancel in-flight request 42; its response must be suppressed.
		_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":42}}`+"\n")
		_ = pw.Close()

		if err := <-done; err != nil {
			t.Fatalf("serveStdio error: %v", err)
		}
		resps := parseResponses(t, out.String())
		// Should have initialize (id=1) + duplicate in-flight error (id=42.0), and NO success response for canceled id=42.
		if len(resps) != 2 {
			t.Fatalf("expected exactly 2 responses (init + duplicate error), got %d:\n%s", len(resps), out.String())
		}
		if resps[1]["error"] == nil || !strings.Contains(resps[1]["error"].(map[string]any)["message"].(string), "duplicate in-flight") {
			t.Fatalf("expected duplicate in-flight error, got %+v", resps[1])
		}
	})

	t.Run("explicit tool deadline timeout emits isError timeout response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		input := initFrame(1) + `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}` + "\n"
		var out bytes.Buffer
		err := serveStdio(context.Background(), sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0)), "0.1.0", strings.NewReader(input), &out, serveOptions{
			toolTimeout:          120 * time.Millisecond,
			eofDrainTimeout:      2 * time.Second,
			writeShutdownTimeout: 100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("serveStdio error: %v", err)
		}
		resps := parseResponses(t, out.String())
		if len(resps) != 2 {
			t.Fatalf("expected 2 responses (init + timeout), got %d:\n%s", len(resps), out.String())
		}
		r77 := resps[1]["result"].(map[string]any)
		if r77["isError"] != true {
			t.Fatalf("expected isError:true timeout response, got %+v", resps[1])
		}
		txt := r77["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(txt, `"timeout"`) {
			t.Fatalf("expected timeout code in content, got %q", txt)
		}
	})

	t.Run("malformed JSON, unknown tool, and unpaired surrogate rejected cleanly", func(t *testing.T) {
		input := strings.Join([]string{
			initFrame(1),
			`{not json}`,
			`{"jsonrpc":"2.0","id":2,"method":"unknown/method"}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sigpac_find_landscape","arguments":{"kind":"\uD800","lat":37.775,"lon":-3.785}}}`,
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":1,"limit":5}}}`,
		}, "\n") + "\n"

		var out bytes.Buffer
		if err := ServeStdio(context.Background(), sigpac.NewClient(), "0.1.0", strings.NewReader(input), &out); err != nil {
			t.Fatalf("ServeStdio error: %v", err)
		}
		resps := parseResponses(t, out.String())
		if len(resps) != 6 {
			t.Fatalf("expected 6 responses, got %d:\n%s", len(resps), out.String())
		}
		for i := 1; i < len(resps); i++ {
			if resps[i]["error"] == nil {
				t.Fatalf("expected JSON-RPC error at response %d, got %+v", i, resps[i])
			}
		}
	})
}
