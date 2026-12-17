package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

const (
	defaultProtocolVersion      = "2025-06-18"
	maxFrameBytes               = 10 << 20 // 10 MiB JSON payload per line (excluding trailing LF/CRLF)
	maxConcurrentToolCalls      = 4
	maxInflightToolCalls        = 16
	defaultToolTimeout          = 25 * time.Second
	eofDrainTimeout             = 5 * time.Second
	defaultWriteShutdownTimeout = 150 * time.Millisecond
	writerQueueCapacity         = maxInflightToolCalls + 16
	defaultMaxToolResponseBytes = 2 << 20 // 2 MiB compact per-result budget
	defaultMaxQueuedOutputBytes = 4 << 20 // 4 MiB aggregate queued output byte budget
	maxJSONValidationDepth      = 64
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

var mcpAllowedLayers = map[string]bool{
	sigpac.LayerRecintos:         true,
	sigpac.LayerCultivoDeclarado: true,
	sigpac.LayerLandscapeArea:    true,
	sigpac.LayerLandscapeLine:    true,
	sigpac.LayerLandscapePoint:   true,
}

var mcpAllowedLandscapeKinds = map[string]bool{
	"area":  true,
	"linea": true,
	"punto": true,
	"all":   true,
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type readEvent struct {
	line     []byte
	tooLarge bool
	err      error
}

type inflightEntry struct {
	token          uint64
	cancel         context.CancelFunc
	clientCanceled *atomic.Bool
}

type serveOptions struct {
	toolTimeout          time.Duration
	eofDrainTimeout      time.Duration
	writeShutdownTimeout time.Duration
	maxToolResponseBytes int
	maxQueuedOutputBytes int
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		toolTimeout:          defaultToolTimeout,
		eofDrainTimeout:      eofDrainTimeout,
		writeShutdownTimeout: defaultWriteShutdownTimeout,
		maxToolResponseBytes: defaultMaxToolResponseBytes,
		maxQueuedOutputBytes: defaultMaxQueuedOutputBytes,
	}
}

type outboundFrame struct {
	payload []byte
	onDone  func()
}

type outboundQueue struct {
	mu       sync.Mutex
	maxCount int
	maxBytes int
	frames   []outboundFrame
	bytes    int
	closed   bool
	spaceCh  chan struct{}
	itemCh   chan struct{}
}

func newOutboundQueue(maxCount, maxBytes int) *outboundQueue {
	return &outboundQueue{
		maxCount: maxCount,
		maxBytes: maxBytes,
		spaceCh:  make(chan struct{}),
		itemCh:   make(chan struct{}),
	}
}

func (q *outboundQueue) push(ctx context.Context, stallTimeout time.Duration, f outboundFrame) error {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return io.ErrClosedPipe
		}
		if len(q.frames) == 0 || (len(q.frames) < q.maxCount && q.bytes+len(f.payload) <= q.maxBytes) {
			q.frames = append(q.frames, f)
			q.bytes += len(f.payload)
			close(q.itemCh)
			q.itemCh = make(chan struct{})
			q.mu.Unlock()
			return nil
		}
		waitCh := q.spaceCh
		q.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(stallTimeout)
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("stdout write backpressure timed out")
		}
	}
}

func (q *outboundQueue) pop() (outboundFrame, bool) {
	for {
		q.mu.Lock()
		if len(q.frames) > 0 {
			f := q.frames[0]
			q.frames[0] = outboundFrame{}
			q.frames = q.frames[1:]
			q.bytes -= len(f.payload)
			close(q.spaceCh)
			q.spaceCh = make(chan struct{})
			q.mu.Unlock()
			return f, true
		}
		if q.closed {
			q.mu.Unlock()
			return outboundFrame{}, false
		}
		waitCh := q.itemCh
		q.mu.Unlock()
		<-waitCh
	}
}

func (q *outboundQueue) close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.spaceCh)
		q.spaceCh = make(chan struct{})
		close(q.itemCh)
		q.itemCh = make(chan struct{})
	}
	q.mu.Unlock()
}

func (q *outboundQueue) drainOnAbort() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.spaceCh)
		q.spaceCh = make(chan struct{})
		close(q.itemCh)
		q.itemCh = make(chan struct{})
	}
	rem := q.frames
	q.frames = nil
	q.bytes = 0
	q.mu.Unlock()

	for _, f := range rem {
		if f.onDone != nil {
			f.onDone()
		}
	}
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
func ServeStdio(ctx context.Context, client *sigpac.Client, version string, stdin io.Reader, stdout io.Writer) error {
	return serveStdio(ctx, client, version, stdin, stdout, defaultServeOptions())
}

func serveStdio(ctx context.Context, client *sigpac.Client, version string, stdin io.Reader, stdout io.Writer, opts serveOptions) error {
	if client == nil {
		client = sigpac.NewClient()
	}
	if version == "" {
		version = "dev"
	}
	if opts.toolTimeout <= 0 {
		opts.toolTimeout = defaultToolTimeout
	}
	if opts.eofDrainTimeout <= 0 {
		opts.eofDrainTimeout = eofDrainTimeout
	}
	if opts.writeShutdownTimeout <= 0 {
		opts.writeShutdownTimeout = defaultWriteShutdownTimeout
	}
	if opts.maxToolResponseBytes <= 0 {
		opts.maxToolResponseBytes = defaultMaxToolResponseBytes
	}
	if opts.maxQueuedOutputBytes <= 0 {
		opts.maxQueuedOutputBytes = defaultMaxQueuedOutputBytes
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	var writeErrMu sync.Mutex
	var fatalWriteErr error
	setWriteErr := func(err error) {
		writeErrMu.Lock()
		if fatalWriteErr == nil {
			fatalWriteErr = err
		}
		writeErrMu.Unlock()
	}
	getWriteErr := func() error {
		writeErrMu.Lock()
		defer writeErrMu.Unlock()
		return fatalWriteErr
	}

	outQ := newOutboundQueue(writerQueueCapacity, opts.maxQueuedOutputBytes)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			frame, ok := outQ.pop()
			if !ok {
				return
			}
			_, err := stdout.Write(frame.payload)
			if frame.onDone != nil {
				frame.onDone()
			}
			if err != nil {
				setWriteErr(err)
				sessionCancel()
				outQ.drainOnAbort()
				return
			}
		}
	}()

	sendFrame := func(resp rpcResponse, onDone func()) error {
		if err := getWriteErr(); err != nil {
			return err
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			return err
		}
		payload := buf.Bytes()
		err := outQ.push(sessionCtx, opts.eofDrainTimeout, outboundFrame{
			payload: payload,
			onDone:  onDone,
		})
		if err != nil {
			if werr := getWriteErr(); werr != nil {
				return werr
			}
			if sessionCtx.Err() == nil {
				setWriteErr(err)
				sessionCancel()
				return err
			}
			return nil
		}
		return nil
	}

	send := func(resp rpcResponse) error {
		return sendFrame(resp, nil)
	}

	events := make(chan readEvent, 1)
	go readFrames(sessionCtx, stdin, events)

	var inflightMu sync.Mutex
	inflight := map[string]inflightEntry{}
	var tokenSeq atomic.Uint64
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	initialized := false

	waitWorkers := func(drain time.Duration) {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		if drain <= 0 {
			sessionCancel()
			<-done
			return
		}
		timer := time.NewTimer(drain)
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
			sessionCancel()
			<-done
		case <-timer.C:
			// Cancel remaining slow upstream work on EOF drain expiry; this is a clean
			// worker cancellation, not a stdout failure.
			sessionCancel()
			<-done
		}
	}

	shutdown := func(eofDrain time.Duration) error {
		waitWorkers(eofDrain)
		outQ.close()

		if eofDrain > 0 && ctx.Err() == nil && getWriteErr() == nil {
			// Give stdout its own dedicated flush window independent of worker drain time.
			flushTimer := time.NewTimer(eofDrain)
			defer flushTimer.Stop()
			select {
			case <-writerDone:
				return getWriteErr()
			case <-ctx.Done():
			case <-flushTimer.C:
				sessionCancel()
				outQ.drainOnAbort()
				if werr := getWriteErr(); werr != nil {
					return werr
				}
				return errors.New("stdout flush timed out during EOF shutdown")
			}
		}

		timer := time.NewTimer(opts.writeShutdownTimeout)
		defer timer.Stop()
		select {
		case <-writerDone:
		case <-timer.C:
			outQ.drainOnAbort()
		}
		return getWriteErr()
	}

	for {
		var ev readEvent
		var ok bool
		select {
		case <-sessionCtx.Done():
			return shutdown(0)
		case ev, ok = <-events:
			if !ok {
				return shutdown(opts.eofDrainTimeout)
			}
		}

		if ev.err != nil {
			if werr := shutdown(0); werr != nil {
				return werr
			}
			return ev.err
		}
		if ev.tooLarge {
			if err := send(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: frame exceeds %d-byte limit", maxFrameBytes)},
			}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		trimmed := trimJSONWhitespace(ev.line)
		if len(trimmed) == 0 {
			continue
		}
		if !utf8.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: invalid UTF-8"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if !json.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: malformed JSON"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if sigpac.HasUnpairedSurrogateEscape(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: unpaired UTF-16 surrogate escape"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if trimmed[0] != '{' {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		raw, err := parseObjectNoDuplicateKeys(trimmed)
		if err != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if _, hasResult := raw["result"]; hasResult {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: conflicting JSON-RPC envelope fields (unexpected result)"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		if _, hasErr := raw["error"]; hasErr {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: conflicting JSON-RPC envelope fields (unexpected error)"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		var extErr error
		for k, v := range raw {
			if k == "jsonrpc" || k == "method" || k == "id" || k == "params" {
				continue
			}
			if err := validateJSONStreaming(sessionCtx, v, maxJSONValidationDepth); err != nil {
				if sessionCtx.Err() != nil {
					return shutdown(0)
				}
				extErr = err
				break
			}
		}
		if extErr != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + extErr.Error()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		var jrpc string
		if rawJrpc, ok := raw["jsonrpc"]; !ok || sigpac.HasUnpairedSurrogateEscape(rawJrpc) || json.Unmarshal(rawJrpc, &jrpc) != nil || jrpc != "2.0" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}
		var method string
		if rawMethod, ok := raw["method"]; !ok || sigpac.HasUnpairedSurrogateEscape(rawMethod) || json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		idRaw, hasID := raw["id"]
		if !hasID {
			if method == "notifications/cancelled" {
				if p, ok := raw["params"]; ok {
					if err := validateJSONStreaming(sessionCtx, p, maxJSONValidationDepth); err == nil {
						if key, ok := parseCancelledNotificationParams(p); ok {
							inflightMu.Lock()
							if entry, exists := inflight[key]; exists {
								entry.clientCanceled.Store(true)
								entry.cancel()
							}
							inflightMu.Unlock()
						}
					}
				}
			}
			continue
		}

		idKey, validID := canonicalRequestID(idRaw)
		if !validID {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a string or integer"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		inflightMu.Lock()
		_, dupInflight := inflight[idKey]
		inflightMu.Unlock()
		if dupInflight {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
			continue
		}

		params, hasParams := raw["params"]
		if hasParams {
			if err := validateJSONStreaming(sessionCtx, params, maxJSONValidationDepth); err != nil {
				if sessionCtx.Err() != nil {
					return shutdown(0)
				}
				if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid params: " + err.Error()}}); serr != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return serr
				}
				continue
			}
		}

		switch method {
		case "initialize":
			if initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			resp, okInit := handleInitialize(idRaw, version, params, hasParams)
			if okInit {
				initialized = true
			}
			if err := send(resp); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/list":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}); serr != nil {
						if werr := shutdown(0); werr != nil {
							return werr
						}
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}

		case "tools/call":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if !hasParams {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}

			reqCtx, cancel := context.WithTimeout(sessionCtx, opts.toolTimeout)
			tok := tokenSeq.Add(1)
			clientCanceled := &atomic.Bool{}

			inflightMu.Lock()
			if _, dup := inflight[idKey]; dup {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			if len(inflight) >= maxInflightToolCalls {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}); err != nil {
					if werr := shutdown(0); werr != nil {
						return werr
					}
					return err
				}
				continue
			}
			inflight[idKey] = inflightEntry{token: tok, cancel: cancel, clientCanceled: clientCanceled}
			inflightMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				var releaseOnce sync.Once
				releaseID := func() {
					releaseOnce.Do(func() {
						inflightMu.Lock()
						if cur, exists := inflight[idKey]; exists && cur.token == tok {
							delete(inflight, idKey)
						}
						inflightMu.Unlock()
					})
				}
				enqueued := false
				defer func() {
					cancel()
					if !enqueued {
						releaseID()
					}
				}()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					if !clientCanceled.Load() && sessionCtx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
						resp := toolJSONResponseBudget(idCopy, map[string]any{
							"error": map[string]any{
								"code":    "timeout",
								"message": "tool call timed out waiting for execution slot",
							},
						}, true, opts.maxToolResponseBytes)
						if err := sendFrame(resp, releaseID); err == nil {
							enqueued = true
						}
					}
					return
				}

				resp := handleToolCall(reqCtx, client, idCopy, paramsCopy, opts.maxToolResponseBytes)
				if clientCanceled.Load() || sessionCtx.Err() != nil {
					return
				}
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					timeoutResp := toolJSONResponseBudget(idCopy, map[string]any{
						"error": map[string]any{
							"code":    "timeout",
							"message": "tool call timed out",
						},
					}, true, opts.maxToolResponseBytes)
					if err := sendFrame(timeoutResp, releaseID); err == nil {
						enqueued = true
					}
					return
				}
				if reqCtx.Err() != nil {
					return
				}
				if err := sendFrame(resp, releaseID); err == nil {
					enqueued = true
				}
			}()

		default:
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}}); err != nil {
				if werr := shutdown(0); werr != nil {
					return werr
				}
				return err
			}
		}
	}
}

func readFrames(ctx context.Context, r io.Reader, out chan<- readEvent) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer

	for {
		buf.Reset()
		tooLarge := false
		for {
			chunk, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes+2 {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				continue
			}
			if err != nil {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				if errors.Is(err, io.EOF) {
					if tooLarge {
						select {
						case out <- readEvent{tooLarge: true}:
						case <-ctx.Done():
						}
					} else if buf.Len() > 0 {
						line := append([]byte(nil), buf.Bytes()...)
						select {
						case out <- readEvent{line: line}:
						case <-ctx.Done():
						}
					}
					return
				}
				select {
				case out <- readEvent{err: err}:
				case <-ctx.Done():
				}
				return
			}

			if !tooLarge {
				if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
					chunk = chunk[:len(chunk)-1]
				}
				if buf.Len()+len(chunk) > maxFrameBytes+1 {
					tooLarge = true
					buf.Reset()
				} else {
					buf.Write(chunk)
					b := buf.Bytes()
					if len(b) > 0 && b[len(b)-1] == '\r' {
						buf.Truncate(len(b) - 1)
					}
					if buf.Len() > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					}
				}
			}

			ev := readEvent{tooLarge: tooLarge}
			if !tooLarge {
				ev.line = append([]byte(nil), buf.Bytes()...)
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
			break
		}
	}
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONWhitespace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONWhitespace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func canonicalRequestID(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		if sigpac.HasUnpairedSurrogateEscape(trimmed) {
			return "", false
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		n, err := sigpac.ParseExactJSONInt64(trimmed)
		if err != nil {
			return "", false
		}
		return "n:" + strconv.FormatInt(n, 10), true
	}
	return "", false
}

func parseCancelledNotificationParams(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return "", false
	}
	var reqIDRaw json.RawMessage
	var hasReqID bool
	for k, v := range fields {
		switch k {
		case "requestId":
			reqIDRaw = v
			hasReqID = true
		case "reason":
			if _, err := decodeString(v, "reason"); err != nil {
				return "", false
			}
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return "", false
			}
		default:
			return "", false
		}
	}
	if !hasReqID {
		return "", false
	}
	return canonicalRequestID(reqIDRaw)
}

func parseObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens")
	}
	return fields, nil
}

type jsonContainerFrame struct {
	kind      byte
	expectKey bool
	seenKeys  map[string]struct{}
}

func validateJSONStreaming(ctx context.Context, raw []byte, maxDepth int) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var stack []jsonContainerFrame
	tokensSeen := 0
	sawRoot := false

	for {
		if ctx != nil && tokensSeen&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if !sawRoot || len(stack) != 0 {
				return errors.New("unexpected EOF in JSON value")
			}
			return nil
		}
		if err != nil {
			return err
		}
		tokensSeen++

		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				if len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{
					kind:      '{',
					expectKey: true,
					seenKeys:  make(map[string]struct{}),
				})
			case '[':
				if len(stack) >= maxDepth {
					return errors.New("JSON nesting depth exceeded")
				}
				sawRoot = true
				stack = append(stack, jsonContainerFrame{kind: '['})
			case '}':
				if len(stack) == 0 || stack[len(stack)-1].kind != '{' {
					return errors.New("mismatched closing brace")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			case ']':
				if len(stack) == 0 || stack[len(stack)-1].kind != '[' {
					return errors.New("mismatched closing bracket")
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
					stack[len(stack)-1].expectKey = true
				}
			default:
				return fmt.Errorf("unexpected JSON delimiter %q", delim)
			}
			continue
		}

		sawRoot = true
		if len(stack) > 0 && stack[len(stack)-1].kind == '{' {
			top := &stack[len(stack)-1]
			if top.expectKey {
				key, ok := tok.(string)
				if !ok {
					return errors.New("expected string key")
				}
				if _, dup := top.seenKeys[key]; dup {
					return fmt.Errorf("duplicate key %q", key)
				}
				top.seenKeys[key] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		}
	}
}

func validateMetaObject(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("_meta must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	if v, ok := fields["progressToken"]; ok && !isValidProgressToken(v) {
		return errors.New("_meta.progressToken must be a string or integer")
	}
	return nil
}

func isValidProgressToken(raw json.RawMessage) bool {
	tv := trimJSONWhitespace(raw)
	if len(tv) == 0 {
		return false
	}
	if tv[0] == '"' {
		if sigpac.HasUnpairedSurrogateEscape(tv) {
			return false
		}
		var s string
		return json.Unmarshal(tv, &s) == nil
	}
	if (tv[0] >= '0' && tv[0] <= '9') || tv[0] == '-' {
		_, err := sigpac.ParseExactJSONInt64(tv)
		return err == nil
	}
	return false
}

func validateEmptyObjectParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if k != "_meta" {
			return fmt.Errorf("unexpected parameter %q", k)
		}
		if err := validateMetaObject(v); err != nil {
			return err
		}
	}
	return nil
}

func validateToolsListParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		switch k {
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return err
			}
		case "cursor":
			s, err := decodeString(v, "cursor")
			if err != nil {
				return errors.New("cursor must be a string")
			}
			if s != "" {
				return errors.New("invalid cursor: tools/list does not support pagination")
			}
		default:
			return fmt.Errorf("unexpected parameter %q", k)
		}
	}
	return nil
}

func validateClientCapabilities(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("capabilities must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	if rawRoots, ok := fields["roots"]; ok {
		tr := trimJSONWhitespace(rawRoots)
		if len(tr) == 0 || tr[0] != '{' {
			return errors.New("capabilities.roots must be a JSON object")
		}
		rootsFields, err := parseObjectNoDuplicateKeys(tr)
		if err != nil {
			return fmt.Errorf("capabilities.roots: %w", err)
		}
		if rawLC, okLC := rootsFields["listChanged"]; okLC {
			tlc := trimJSONWhitespace(rawLC)
			if !bytes.Equal(tlc, []byte("true")) && !bytes.Equal(tlc, []byte("false")) {
				return errors.New("capabilities.roots.listChanged must be a boolean")
			}
		}
	}
	for _, key := range []string{"sampling", "elicitation", "experimental"} {
		if rawVal, ok := fields[key]; ok {
			tv := trimJSONWhitespace(rawVal)
			if len(tv) == 0 || tv[0] != '{' {
				return fmt.Errorf("capabilities.%s must be a JSON object", key)
			}
		}
	}
	return nil
}

func handleInitialize(id json.RawMessage, version string, rawParams json.RawMessage, hasParams bool) (rpcResponse, bool) {
	if !hasParams {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: params object is required"}}, false
	}
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: expected JSON object"}}, false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	if rawMeta, ok := fields["_meta"]; ok {
		if err := validateMetaObject(rawMeta); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
		}
	}
	rawProto, okProto := fields["protocolVersion"]
	if !okProto {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}
	protoReq, err := decodeString(rawProto, "protocolVersion")
	if err != nil || strings.TrimSpace(protoReq) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}
	rawCaps, okCaps := fields["capabilities"]
	if !okCaps {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: capabilities must be a JSON object"}}, false
	}
	if err := validateClientCapabilities(rawCaps); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}
	rawClient, okClient := fields["clientInfo"]
	trimmedClient := trimJSONWhitespace(rawClient)
	if !okClient || len(trimmedClient) == 0 || trimmedClient[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo must be a JSON object"}}, false
	}
	clientFields, err := parseObjectNoDuplicateKeys(trimmedClient)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo: " + err.Error()}}, false
	}
	rn, okN := clientFields["name"]
	if !okN {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}
	clientName, err := decodeString(rn, "clientInfo.name")
	if err != nil || strings.TrimSpace(clientName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}
	rv, okV := clientFields["version"]
	if !okV {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.version must be a non-empty string"}}, false
	}
	clientVer, err := decodeString(rv, "clientInfo.version")
	if err != nil || strings.TrimSpace(clientVer) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.version must be a non-empty string"}}, false
	}

	proto := defaultProtocolVersion
	if supportedProtocolVersions[protoReq] {
		proto = protoReq
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "sigpac-cli", "version": version},
		},
	}, true
}

func bboxSchemaProp() map[string]any {
	return map[string]any{
		"type":        "array",
		"minItems":    4,
		"maxItems":    4,
		"items":       map[string]any{"type": "number"},
		"description": "CRS84 bounding box [minLon, minLat, maxLon, maxLat] within Spain bounds (lon [-20, 6], lat [26, 45]) and max span 0.05° x 0.05°.",
	}
}

func listTools() []toolDefinition {
	ro := toolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   true,
	}

	return []toolDefinition{
		{
			Name:        "sigpac_list_collections",
			Description: "List available Spain FEGA/MAPA SIGPAC OGC API Features collections (recintos, cultivo_declarado, elementos_paisaje_area, elementos_paisaje_linea, elementos_paisaje_punto; CC-BY 4.0).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
			Annotations: ro,
		},
		{
			Name:        "sigpac_find_parcels",
			Description: "Find SIGPAC agricultural enclosures (recintos) by exact dn_pk OR by a small spatial area (bbox or lat+lon+radius_m <= 1000 m, max bbox 0.05° x 0.05°). Returns compact geometry summaries (type, centroid, bbox) by default.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"dn_pk":            map[string]any{"type": "integer", "minimum": 1, "description": "Exact SIGPAC enclosure primary key (dn_pk). Mutually exclusive with spatial arguments."},
					"bbox":             bboxSchemaProp(),
					"lat":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLat, "maximum": sigpac.SpainMaxLat, "description": "WGS84 latitude in Spain [26.0, 45.0]. Must be paired with lon."},
					"lon":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLon, "maximum": sigpac.SpainMaxLon, "description": "WGS84 longitude in Spain [-20.0, 6.0]. Must be paired with lat."},
					"radius_m":         map[string]any{"type": "number", "minimum": sigpac.MinRadiusM, "maximum": sigpac.MaxRadiusM, "description": "Search radius in meters around lat/lon (default 100, max 1000)."},
					"limit":            map[string]any{"type": "integer", "minimum": sigpac.MinLimit, "maximum": sigpac.MaxLimit, "description": "Maximum enclosures to return (default 10, max 100)."},
					"offset":           map[string]any{"type": "integer", "minimum": 0, "maximum": sigpac.MaxOffset, "description": "Pagination offset (0..10000; spatial queries only)."},
					"include_geometry": map[string]any{"type": "boolean", "description": "Include raw GeoJSON geometry coordinates (default false)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "sigpac_find_crops",
			Description: "Find SIGPAC declared crops (cultivo_declarado) within a validated small spatial area in Spain (bbox or lat+lon+radius_m <= 1000 m, max bbox 0.05° x 0.05°).",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"bbox":             bboxSchemaProp(),
					"lat":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLat, "maximum": sigpac.SpainMaxLat, "description": "WGS84 latitude in Spain [26.0, 45.0]. Must be paired with lon."},
					"lon":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLon, "maximum": sigpac.SpainMaxLon, "description": "WGS84 longitude in Spain [-20.0, 6.0]. Must be paired with lat."},
					"radius_m":         map[string]any{"type": "number", "minimum": sigpac.MinRadiusM, "maximum": sigpac.MaxRadiusM, "description": "Search radius in meters around lat/lon (default 100, max 1000)."},
					"limit":            map[string]any{"type": "integer", "minimum": sigpac.MinLimit, "maximum": sigpac.MaxLimit, "description": "Maximum declared crop features to return (default 10, max 100)."},
					"offset":           map[string]any{"type": "integer", "minimum": 0, "maximum": sigpac.MaxOffset, "description": "Pagination offset (0..10000)."},
					"include_geometry": map[string]any{"type": "boolean", "description": "Include raw GeoJSON geometry coordinates (default false)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "sigpac_find_landscape",
			Description: "Find SIGPAC landscape elements (elementos_paisaje_area, elementos_paisaje_linea, elementos_paisaje_punto) within a validated small spatial area in Spain.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"kind":             map[string]any{"type": "string", "enum": sigpac.ValidLandscapeKinds, "description": "Landscape geometry kind: area, linea, punto, or all (default all)."},
					"bbox":             bboxSchemaProp(),
					"lat":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLat, "maximum": sigpac.SpainMaxLat, "description": "WGS84 latitude in Spain [26.0, 45.0]. Must be paired with lon."},
					"lon":              map[string]any{"type": "number", "minimum": sigpac.SpainMinLon, "maximum": sigpac.SpainMaxLon, "description": "WGS84 longitude in Spain [-20.0, 6.0]. Must be paired with lat."},
					"radius_m":         map[string]any{"type": "number", "minimum": sigpac.MinRadiusM, "maximum": sigpac.MaxRadiusM, "description": "Search radius in meters around lat/lon (default 100, max 1000)."},
					"limit":            map[string]any{"type": "integer", "minimum": sigpac.MinLimit, "maximum": sigpac.MaxLimit, "description": "Maximum features per queried layer (default 10, max 100)."},
					"offset":           map[string]any{"type": "integer", "minimum": 0, "maximum": sigpac.MaxOffset, "description": "Pagination offset (0..10000)."},
					"include_geometry": map[string]any{"type": "boolean", "description": "Include raw GeoJSON geometry coordinates (default false)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "sigpac_count_features",
			Description: "Count SIGPAC features (upstream numberMatched) in one layer for either a single Spanish INE province (1..52) or a validated small spatial area (bbox or lat+lon+radius_m). Note: province CQL counts are fast on recintos and landscape layers, whereas cultivo_declarado works best with spatial bbox/point.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"layer"},
				"properties": map[string]any{
					"layer":    map[string]any{"type": "string", "enum": sigpac.ValidLayers, "description": "Target SIGPAC OGC API collection."},
					"province": map[string]any{"type": "integer", "minimum": sigpac.MinProvince, "maximum": sigpac.MaxProvince, "description": "Single Spanish INE province code (1..52). Mutually exclusive with spatial arguments."},
					"bbox":     bboxSchemaProp(),
					"lat":      map[string]any{"type": "number", "minimum": sigpac.SpainMinLat, "maximum": sigpac.SpainMaxLat, "description": "WGS84 latitude in Spain [26.0, 45.0]. Must be paired with lon."},
					"lon":      map[string]any{"type": "number", "minimum": sigpac.SpainMinLon, "maximum": sigpac.SpainMaxLon, "description": "WGS84 longitude in Spain [-20.0, 6.0]. Must be paired with lat."},
					"radius_m": map[string]any{"type": "number", "minimum": sigpac.MinRadiusM, "maximum": sigpac.MaxRadiusM, "description": "Search radius in meters around lat/lon (default 100, max 1000)."},
				},
			},
			Annotations: ro,
		},
	}
}

func parseStrictArgs(raw json.RawMessage, allowed map[string]bool) (map[string]json.RawMessage, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
		if bytes.Equal(trimJSONWhitespace(v), []byte("null")) {
			return nil, fmt.Errorf("argument %q must not be null", k)
		}
	}
	return fields, nil
}

func decodeString(raw json.RawMessage, name string) (string, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	if sigpac.HasUnpairedSurrogateEscape(trimmed) {
		return "", fmt.Errorf("argument %q contains an unpaired UTF-16 surrogate escape", name)
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	return s, nil
}

func decodeBool(raw json.RawMessage, name string) (bool, error) {
	trimmed := trimJSONWhitespace(raw)
	if bytes.Equal(trimmed, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, nil
	}
	return false, fmt.Errorf("argument %q must be a boolean", name)
}

func decodeIntRange(raw json.RawMessage, name string, minVal, maxVal int) (int, error) {
	trimmed := trimJSONWhitespace(raw)
	n, err := sigpac.ParseExactJSONInt64(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if n < int64(minVal) || n > int64(maxVal) {
		return 0, fmt.Errorf("argument %q must be an integer between %d and %d", name, minVal, maxVal)
	}
	return int(n), nil
}

func decodePositiveInt64(raw json.RawMessage, name string) (int64, error) {
	trimmed := trimJSONWhitespace(raw)
	n, err := sigpac.ParseExactJSONInt64(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if n <= 0 {
		return 0, fmt.Errorf("argument %q must be a positive integer", name)
	}
	return n, nil
}

func decodeFloat(raw json.RawMessage, name string) (float64, error) {
	trimmed := trimJSONWhitespace(raw)
	v, err := sigpac.ParseExactJSONFloat64(trimmed)
	if err != nil {
		return 0, fmt.Errorf("argument %q must be a finite number: %s", name, err.Error())
	}
	return v, nil
}

func decodeBBoxArg(raw json.RawMessage) (*sigpac.BBox, error) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
	}
	var parts [4][]byte
	count := 0
	for dec.More() {
		if count >= 4 {
			return nil, errors.New("argument \"bbox\" must contain exactly 4 numbers [minLon, minLat, maxLon, maxLat]")
		}
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
		}
		parts[count] = trimJSONWhitespace(elem)
		count++
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("argument \"bbox\" must be a 4-number array [minLon, minLat, maxLon, maxLat]")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("argument \"bbox\" had unexpected trailing tokens")
	}
	if count != 4 {
		return nil, errors.New("argument \"bbox\" must contain exactly 4 numbers [minLon, minLat, maxLon, maxLat]")
	}
	b, err := sigpac.ParseBBoxDecimals(parts)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func decodeSpatialArgs(fields map[string]json.RawMessage, allowPagingAndGeom bool) (sigpac.SpatialQuery, error) {
	var sq sigpac.SpatialQuery
	if r, ok := fields["bbox"]; ok {
		b, err := decodeBBoxArg(r)
		if err != nil {
			return sq, err
		}
		sq.BBox = b
	}
	latRaw, hasLat := fields["lat"]
	lonRaw, hasLon := fields["lon"]
	if hasLat && hasLon {
		lat, lon, err := sigpac.ValidateSpainCoordDecimals(trimJSONWhitespace(latRaw), trimJSONWhitespace(lonRaw))
		if err != nil {
			return sq, err
		}
		sq.Lat = &lat
		sq.Lon = &lon
	} else {
		if hasLat {
			v, err := decodeFloat(latRaw, "lat")
			if err != nil {
				return sq, err
			}
			sq.Lat = &v
		}
		if hasLon {
			v, err := decodeFloat(lonRaw, "lon")
			if err != nil {
				return sq, err
			}
			sq.Lon = &v
		}
	}
	if r, ok := fields["radius_m"]; ok {
		v, err := sigpac.ValidateRadiusDecimal(trimJSONWhitespace(r))
		if err != nil {
			return sq, err
		}
		sq.RadiusM = &v
	}
	if allowPagingAndGeom {
		if r, ok := fields["limit"]; ok {
			v, err := decodeIntRange(r, "limit", sigpac.MinLimit, sigpac.MaxLimit)
			if err != nil {
				return sq, err
			}
			sq.Limit = v
		}
		if r, ok := fields["offset"]; ok {
			v, err := decodeIntRange(r, "offset", 0, sigpac.MaxOffset)
			if err != nil {
				return sq, err
			}
			sq.Offset = v
		}
		if r, ok := fields["include_geometry"]; ok {
			v, err := decodeBool(r, "include_geometry")
			if err != nil {
				return sq, err
			}
			sq.IncludeGeometry = v
		}
	}
	return sq, nil
}

func invalidParamsError(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + msg}}
}

func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	return toolJSONResponseBudget(id, payload, isError, defaultMaxToolResponseBytes)
}

func toolJSONResponseBudget(id json.RawMessage, payload any, isError bool, maxBytes int) rpcResponse {
	b, err := json.Marshal(payload)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: "failed to encode tool response"}}
	}
	resp := rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: string(b)}},
			IsError: isError,
		},
	}
	if !isError && maxBytes > 0 {
		// Check encoded wire envelope size (including JSON string escaping of tool text).
		if envBytes, merr := json.Marshal(resp); merr == nil && len(envBytes) > maxBytes {
			errPayload, _ := json.Marshal(map[string]any{
				"error": map[string]any{
					"code":    "response_too_large",
					"message": fmt.Sprintf("tool response exceeded the %d-byte MCP output budget; narrow the bbox, reduce limit, or omit include_geometry", maxBytes),
				},
			})
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Result: toolCallResult{
					Content: []toolContent{{Type: "text", Text: string(errPayload)}},
					IsError: true,
				},
			}
		}
	}
	return resp
}

func mapDomainError(id json.RawMessage, err error) rpcResponse {
	var valErr *sigpac.ValidationError
	if errors.As(err, &valErr) {
		return invalidParamsError(id, valErr.Message)
	}
	var nfErr *sigpac.NotFoundError
	if errors.As(err, &nfErr) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": nfErr.Message,
			},
		}, true)
	}
	var upErr *sigpac.UpstreamError
	if errors.As(err, &upErr) {
		code := "upstream_error"
		if upErr.Blocked {
			code = "rate_limited"
		}
		errObj := map[string]any{
			"code":    code,
			"message": upErr.Error(),
		}
		if upErr.StatusCode > 0 {
			errObj["status_code"] = upErr.StatusCode
		}
		if upErr.RetryAfter != "" {
			errObj["retry_after"] = upErr.RetryAfter
		}
		return toolJSONResponse(id, map[string]any{
			"error": errObj,
		}, true)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "timeout",
				"message": "request timed out",
			},
		}, true)
	}
	return toolJSONResponse(id, map[string]any{
		"error": map[string]any{
			"code":    "internal_error",
			"message": err.Error(),
		},
	}, true)
}

func handleToolCall(ctx context.Context, client *sigpac.Client, id json.RawMessage, rawParams json.RawMessage, maxResponseBytes int) rpcResponse {
	trimmed := trimJSONWhitespace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: expected JSON object"}}
	}
	topFields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	for k, v := range topFields {
		switch k {
		case "name", "arguments":
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
			}
		default:
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("invalid tools/call params: unknown field %q", k)}}
		}
	}
	rawName, okName := topFields["name"]
	if !okName {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	toolName, err := decodeString(rawName, "name")
	if err != nil || strings.TrimSpace(toolName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	rawArgs := topFields["arguments"]

	switch toolName {
	case "sigpac_list_collections":
		if _, err := parseStrictArgs(rawArgs, map[string]bool{}); err != nil {
			return invalidParamsError(id, err.Error())
		}
		res, err := client.Collections(ctx)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponseBudget(id, res, false, maxResponseBytes)

	case "sigpac_find_parcels":
		allowed := map[string]bool{
			"dn_pk": true, "bbox": true, "lat": true, "lon": true,
			"radius_m": true, "limit": true, "offset": true, "include_geometry": true,
		}
		fields, err := parseStrictArgs(rawArgs, allowed)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		var q sigpac.ParcelQuery
		if r, ok := fields["dn_pk"]; ok {
			v, err := decodePositiveInt64(r, "dn_pk")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
			q.DNPK = &v
		}
		sq, err := decodeSpatialArgs(fields, true)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		q.SpatialQuery = sq
		if _, _, _, _, err := sigpac.ValidateParcelQuery(q); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.FindParcels(ctx, q)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponseBudget(id, res, false, maxResponseBytes)

	case "sigpac_find_crops":
		allowed := map[string]bool{
			"bbox": true, "lat": true, "lon": true,
			"radius_m": true, "limit": true, "offset": true, "include_geometry": true,
		}
		fields, err := parseStrictArgs(rawArgs, allowed)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		sq, err := decodeSpatialArgs(fields, true)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if _, _, _, err := sigpac.ResolveSpatialQuery(sq); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.FindCrops(ctx, sq)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponseBudget(id, res, false, maxResponseBytes)

	case "sigpac_find_landscape":
		allowed := map[string]bool{
			"kind": true, "bbox": true, "lat": true, "lon": true,
			"radius_m": true, "limit": true, "offset": true, "include_geometry": true,
		}
		fields, err := parseStrictArgs(rawArgs, allowed)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		kind := "all"
		if r, ok := fields["kind"]; ok {
			v, err := decodeString(r, "kind")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
			if !mcpAllowedLandscapeKinds[v] {
				return invalidParamsError(id, "kind must be area, linea, punto, or all")
			}
			kind = v
		}
		sq, err := decodeSpatialArgs(fields, true)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if _, _, _, err := sigpac.ResolveSpatialQuery(sq); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.FindLandscape(ctx, kind, sq)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponseBudget(id, res, false, maxResponseBytes)

	case "sigpac_count_features":
		allowed := map[string]bool{
			"layer": true, "province": true, "bbox": true, "lat": true, "lon": true, "radius_m": true,
		}
		fields, err := parseStrictArgs(rawArgs, allowed)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		rawLayer, okLayer := fields["layer"]
		if !okLayer {
			return invalidParamsError(id, "layer is required")
		}
		layer, err := decodeString(rawLayer, "layer")
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		if !mcpAllowedLayers[layer] {
			return invalidParamsError(id, fmt.Sprintf("layer must be one of %s", strings.Join(sigpac.ValidLayers, ", ")))
		}
		q := sigpac.CountQuery{Layer: layer}
		if r, ok := fields["province"]; ok {
			p, err := decodeIntRange(r, "province", sigpac.MinProvince, sigpac.MaxProvince)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
			q.Province = &p
		}
		sq, err := decodeSpatialArgs(fields, false)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		q.BBox = sq.BBox
		q.Lat = sq.Lat
		q.Lon = sq.Lon
		q.RadiusM = sq.RadiusM
		if _, _, _, _, err := sigpac.ValidateCountQuery(q); err != nil {
			return mapDomainError(id, err)
		}
		res, err := client.CountFeatures(ctx, q)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponseBudget(id, res, false, maxResponseBytes)

	default:
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", toolName)}}
	}
}
