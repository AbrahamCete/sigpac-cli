package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

type gatedWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	block   chan struct{}
	started chan struct{}
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	select {
	case g.started <- struct{}{}:
	default:
	}
	<-g.block
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.Write(p)
}

func (g *gatedWriter) String() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.buf.String()
}

func TestM01MCPDecimalBoundaryValidation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":0,"numberReturned":0,"features":[]}`))
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
	input := strings.Join([]string{
		initFrame(1),
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"lat":45.000000000000001,"lon":-3.7}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"lat":40.0,"lon":-3.7,"radius_m":1000.000000000000001}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"bbox":[0.0000005,40,0.05000050000000001,40.01]}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}
	resps := parseResponses(t, out.String())
	if len(resps) != 4 {
		t.Fatalf("expected 4 responses, got %d:\n%s", len(resps), out.String())
	}
	for i := 1; i < 4; i++ {
		errObj, ok := resps[i]["error"].(map[string]any)
		if !ok || int(errObj["code"].(float64)) != -32602 {
			t.Fatalf("response %d expected -32602, got %+v", i, resps[i])
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits for over-boundary decimals, got %d", hits.Load())
	}
}

func TestM10MCPBBoxStreamingStopsEarly(t *testing.T) {
	var b strings.Builder
	b.Grow(1024 * 1024)
	b.WriteByte('[')
	for i := 0; i < 500000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('1')
	}
	b.WriteByte(']')
	raw := json.RawMessage(b.String())

	if _, err := decodeBBoxArg(raw); err == nil {
		t.Fatal("expected error for 500,000-element bbox")
	}
	allocs := testing.AllocsPerRun(2, func() {
		_, _ = decodeBBoxArg(raw)
	})
	// Streaming decoder stops after 4 elements, so allocs must be tiny (<< 1000, not 500,000!).
	if allocs > 500 {
		t.Fatalf("decodeBBoxArg allocated %v times on 500k array (must stop streaming at element 5)", allocs)
	}
}

func TestM11MCPCompactOutputAndResponseByteBudget(t *testing.T) {
	t.Run("tool output uses compact JSON without indentation bloat", func(t *testing.T) {
		resp := toolJSONResponse(json.RawMessage("1"), map[string]any{"a": 1, "b": []int{1, 2, 3}}, false)
		tr := resp.Result.(toolCallResult)
		if strings.Contains(tr.Content[0].Text, "\n  ") {
			t.Fatalf("expected compact JSON tool text, got indented: %q", tr.Content[0].Text)
		}
	})

	t.Run("oversized tool result returns actionable isError tool response within budget", func(t *testing.T) {
		// Build a response whose JSON exceeds a small test budget (4 KiB).
		pad := strings.Repeat("A", 1024)
		body := fmt.Sprintf(`{"collections":[{"id":"recintos","title":%q,"description":%q},{"id":"c2","title":%q,"description":%q}]}`, pad, pad, pad, pad)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()

		client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
		input := initFrame(1) + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}` + "\n"
		var out bytes.Buffer
		opts := defaultServeOptions()
		opts.maxToolResponseBytes = 2048
		if err := serveStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out, opts); err != nil {
			t.Fatalf("serveStdio error: %v", err)
		}
		resps := parseResponses(t, out.String())
		if len(resps) != 2 {
			t.Fatalf("expected 2 responses, got %d", len(resps))
		}
		res2 := resps[1]["result"].(map[string]any)
		if res2["isError"] != true {
			t.Fatalf("expected isError:true for oversized tool output, got %+v", resps[1])
		}
		txt := res2["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(txt, "response_too_large") {
			t.Fatalf("expected response_too_large code, got %q", txt)
		}
	})
}

func TestM12SaturatedOutputQueueExitsWithinBoundedTimeoutWithoutSIGTERM(t *testing.T) {
	gw := &gatedWriter{
		block:   make(chan struct{}),
		started: make(chan struct{}, 1),
	}
	defer close(gw.block)

	// Send 1 ping with large ID + 45 small pings, then EOF (same pattern as M12 audit repro).
	var sb strings.Builder
	sb.WriteString(`{"jsonrpc":"2.0","id":"` + strings.Repeat("x", 4096) + `","method":"ping"}` + "\n")
	for i := 0; i < 45; i++ {
		sb.WriteString(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", i+1))
	}

	opts := defaultServeOptions()
	opts.eofDrainTimeout = 200 * time.Millisecond
	opts.writeShutdownTimeout = 50 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), sigpac.NewClient(), "0.1.0", strings.NewReader(sb.String()), gw, opts)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error when stdout is permanently blocked under backpressure")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("serveStdio deadlocked with saturated output queue and finite stdin")
	}
}

func TestM13SlowUpstreamAtEOFNotBlamedOnStdout(t *testing.T) {
	t.Run("slow GET followed by EOF with healthy stdout exits cleanly without stdout error", func(t *testing.T) {
		started := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
		input := initFrame(1) + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}` + "\n"

		opts := defaultServeOptions()
		opts.toolTimeout = 5 * time.Second
		opts.eofDrainTimeout = 150 * time.Millisecond
		opts.writeShutdownTimeout = 100 * time.Millisecond

		var out bytes.Buffer
		err := serveStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out, opts)
		if err != nil {
			t.Fatalf("slow upstream at EOF with healthy stdout should NOT fail with stdout error, got: %v", err)
		}
	})

	t.Run("actually blocked stdout at EOF DOES report stdout flush timeout", func(t *testing.T) {
		gw := &gatedWriter{
			block:   make(chan struct{}),
			started: make(chan struct{}, 1),
		}
		defer close(gw.block)

		input := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
		opts := defaultServeOptions()
		opts.eofDrainTimeout = 150 * time.Millisecond
		opts.writeShutdownTimeout = 50 * time.Millisecond

		err := serveStdio(context.Background(), sigpac.NewClient(), "0.1.0", strings.NewReader(input), gw, opts)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "stdout") {
			t.Fatalf("expected stdout flush timeout error when stdout is blocked, got %v", err)
		}
	})
}

func TestL01ToolIDRetainedUntilStdoutWriteCompletes(t *testing.T) {
	var hits atomic.Int32
	firstDone := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			defer func() {
				select {
				case firstDone <- struct{}{}:
				default:
				}
			}()
		}
		_, _ = w.Write([]byte(`{"collections":[]}`))
	}))
	defer srv.Close()

	gw := &gatedWriter{
		block:   make(chan struct{}),
		started: make(chan struct{}, 1),
	}
	unblocked := false
	defer func() {
		if !unblocked {
			close(gw.block)
		}
	}()

	pr, pw := io.Pipe()
	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
	opts := defaultServeOptions()
	opts.toolTimeout = 5 * time.Second
	opts.eofDrainTimeout = 2 * time.Second

	done := make(chan error, 1)
	go func() {
		done <- serveStdio(context.Background(), client, "0.1.0", pr, gw, opts)
	}()

	// First request blocks the writer goroutine on gw.Write.
	_, _ = io.WriteString(pw, initFrame(1))
	<-gw.started

	// Dispatch tool call with id=42; its HTTP GET completes quickly, then its reply sits in the queue behind init's blocked write.
	_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}`+"\n")
	<-firstDone
	// Allow worker goroutine to enqueue its response into the outbound queue.
	time.Sleep(40 * time.Millisecond)

	// Reusing id=42 BEFORE the first id=42 reply is written to stdout MUST collide with ZERO second GET!
	_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{}}}`+"\n")
	time.Sleep(40 * time.Millisecond)

	// Unblock stdout and close stdin so everything flushes cleanly.
	unblocked = true
	close(gw.block)
	_ = pw.Close()

	if err := <-done; err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 upstream GET (duplicate unflushed id=42 rejected), got %d", hits.Load())
	}
	resps := parseResponses(t, gw.String())
	sawDup := false
	for _, r := range resps {
		if errObj, ok := r["error"].(map[string]any); ok {
			if strings.Contains(errObj["message"].(string), "duplicate in-flight") {
				sawDup = true
			}
		}
	}
	if !sawDup {
		t.Fatalf("expected duplicate in-flight error for reused unflushed ID 42, got:\n%s", gw.String())
	}
}

func TestL02WholeFrameSurrogatesAndConflictingEnvelopeRejected(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"collections":[]}`))
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
	input := strings.Join([]string{
		initFrame(1),
		// Unpaired surrogate in extension key
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","\uD800":1,"params":{"name":"sigpac_list_collections","arguments":{}}}`,
		// Unpaired surrogate in extension value
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","_ext":"\uD800","params":{"name":"sigpac_list_collections","arguments":{}}}`,
		// Unpaired surrogate in _meta.note
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sigpac_list_collections","arguments":{},"_meta":{"note":"\uDC00"}}}`,
		// Conflicting JSON-RPC envelope (method + result + error)
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","result":{},"error":{"code":-1,"message":"x"},"params":{"name":"sigpac_list_collections","arguments":{}}}`,
		// Legitimate extension + _meta.note should still succeed!
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","_ext":{"ok":true},"params":{"name":"sigpac_list_collections","arguments":{},"_meta":{"note":"valid"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 GET (only valid id=6), got %d", hits.Load())
	}
	resps := parseResponses(t, out.String())
	if len(resps) != 6 {
		t.Fatalf("expected 6 responses, got %d:\n%s", len(resps), out.String())
	}
	for i := 1; i <= 4; i++ {
		if resps[i]["error"] == nil {
			t.Fatalf("response %d expected JSON-RPC error, got %+v", i, resps[i])
		}
	}
	if resps[5]["result"] == nil {
		t.Fatalf("valid extension request id=6 should succeed, got %+v", resps[5])
	}
}

func TestL09MCPJSONDepthExactCeiling(t *testing.T) {
	nested := func(n int) []byte {
		return []byte(strings.Repeat("[", n) + strings.Repeat("]", n))
	}
	if err := validateJSONStreaming(context.Background(), nested(maxJSONValidationDepth), maxJSONValidationDepth); err != nil {
		t.Fatalf("depth %d should pass, got %v", maxJSONValidationDepth, err)
	}
	if err := validateJSONStreaming(context.Background(), nested(maxJSONValidationDepth+1), maxJSONValidationDepth); err == nil {
		t.Fatalf("depth %d should fail, but passed", maxJSONValidationDepth+1)
	}
}

func TestMCPDataHonestyCrossCheckH01H03H04M04M05(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case q.Get("filter") == "dn_pk=1112659123":
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":1112659123,"geometry":{"type":"Polygon","coordinates":[[[-3.7810394314923546,37.77383927314143],[-3.781102746716306,37.77388673148002],[-3.7810591222604586,37.77391971762372],[-3.7810575514917106,37.77391972768201],[-3.780989549945417,37.77387463639302],[-3.7809911198759742,37.77387462633474],[-3.7810394314923546,37.77383927314143]]]},"properties":{"dn_pk":1112659123}}]}`))
		case q.Get("filter") == "dn_pk=10":
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":11,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":11}}]}`))
		case q.Get("filter") == "dn_pk=20":
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":20,"geometry":{"type":"Point","coordinates":[null,37.77]},"properties":{"dn_pk":20}}]}`))
		case q.Get("filter") == "provincia=28":
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":100,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1,"provincia":3}}]}`))
		case q.Get("filter") == "provincia=23":
			_, _ = w.Write([]byte(`{"type":"FeatureCollection","numberMatched":43,"numberReturned":1,"features":[{"type":"Feature","id":1,"geometry":{"type":"Point","coordinates":[-3.78,37.77]},"properties":{"dn_pk":1,"provincia":23}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := sigpac.NewClient(sigpac.WithBaseURL(srv.URL), sigpac.WithRetryDelay(0))
	input := strings.Join([]string{
		initFrame(1),
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":1112659123}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":10}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sigpac_find_parcels","arguments":{"dn_pk":20}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sigpac_count_features","arguments":{"layer":"recintos","province":28}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sigpac_count_features","arguments":{"layer":"recintos","province":23}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}
	resps := parseResponses(t, out.String())
	byID := map[int]map[string]any{}
	for _, r := range resps {
		byID[int(r["id"].(float64))] = r
	}

	// ID 2 (H01): accurate centroid inside bbox.
	txt2 := byID[2]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var pRes sigpac.ParcelSearchResult
	if err := json.Unmarshal([]byte(txt2), &pRes); err != nil {
		t.Fatal(err)
	}
	c := pRes.Parcels[0].Geometry.Centroid
	b := pRes.Parcels[0].Geometry.BBox
	if c[0] < b[0] || c[0] > b[2] || c[1] < b[1] || c[1] > b[3] {
		t.Fatalf("MCP H01 centroid %v outside bbox %v", c, b)
	}

	// ID 3 (H03): mismatched dn_pk -> isError: true.
	if byID[3]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("MCP H03 expected isError:true for wrong dn_pk, got %+v", byID[3])
	}

	// ID 4 (H04): null coordinate omitted with warning, never zero.
	txt4 := byID[4]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var pRes4 sigpac.ParcelSearchResult
	if err := json.Unmarshal([]byte(txt4), &pRes4); err != nil {
		t.Fatal(err)
	}
	if pRes4.Parcels[0].Geometry != nil || len(pRes4.Parcels[0].Warnings) == 0 {
		t.Fatalf("MCP H04 expected nil geometry + warning for null coordinate, got %+v", pRes4.Parcels[0])
	}

	// ID 5 (M04): province mismatch -> isError: true.
	if byID[5]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("MCP M04 expected isError:true for province mismatch, got %+v", byID[5])
	}

	// ID 6 (M05): count emits sample warning.
	txt6 := byID[6]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var cRes sigpac.CountResult
	if err := json.Unmarshal([]byte(txt6), &cRes); err != nil {
		t.Fatal(err)
	}
	if len(cRes.Warnings) == 0 || !strings.Contains(strings.ToLower(cRes.Warnings[0]), "sample") {
		t.Fatalf("MCP M05 expected sample warning, got %v", cRes.Warnings)
	}
}

func TestM11OutboundQueueAggregateByteBudget(t *testing.T) {
	q := newOutboundQueue(32, 100)
	if err := q.push(context.Background(), 50*time.Millisecond, outboundFrame{payload: make([]byte, 60)}); err != nil {
		t.Fatalf("first push within byte budget failed: %v", err)
	}
	// Second 60-byte push exceeds 100-byte aggregate budget even though frame count is 1 < 32.
	err := q.push(context.Background(), 50*time.Millisecond, outboundFrame{payload: make([]byte, 60)})
	if err == nil || !strings.Contains(err.Error(), "backpressure") {
		t.Fatalf("expected backpressure error when aggregate queued bytes exceed budget, got %v", err)
	}
	// Popping the first frame frees byte budget so the next push succeeds.
	if _, ok := q.pop(); !ok {
		t.Fatal("expected first frame from pop")
	}
	if err := q.push(context.Background(), 50*time.Millisecond, outboundFrame{payload: make([]byte, 60)}); err != nil {
		t.Fatalf("push after pop failed: %v", err)
	}
}
