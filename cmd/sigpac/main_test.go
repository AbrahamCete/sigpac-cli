package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sigpac")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("failed to build cmd/sigpac test binary: %v\n%s", err, out)
	}
	return bin
}

func TestResolveVersion(t *testing.T) {
	orig := version
	defer func() { version = orig }()

	version = "0.1.0"
	if got := resolveVersion(); got != "0.1.0" {
		t.Fatalf("resolveVersion() = %q, want 0.1.0", got)
	}
	version = ""
	if got := resolveVersion(); strings.TrimSpace(got) == "" {
		t.Fatal("resolveVersion() returned empty string")
	}
}

func TestMainEmptyBaseURLFailsClosed(t *testing.T) {
	bin := buildTestBinary(t)

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	tests := []struct {
		name   string
		envVal string
	}{
		{name: "explicit empty string", envVal: ""},
		{name: "explicit whitespace", envVal: "   \t  "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxyHits.Store(0)
			cmd := exec.Command(bin, "collections")
			cmd.Env = append(os.Environ(),
				"SIGPAC_BASE_URL="+tt.envVal,
				"HTTP_PROXY="+proxySrv.URL,
				"HTTPS_PROXY="+proxySrv.URL,
				"NO_PROXY=",
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()

			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected exit error, got err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if exitErr.ExitCode() != 2 {
				t.Fatalf("expected exit code 2 for SIGPAC_BASE_URL=%q, got %d (stderr=%q)", tt.envVal, exitErr.ExitCode(), stderr.String())
			}
			if proxyHits.Load() != 0 {
				t.Fatalf("expected 0 proxy hits when SIGPAC_BASE_URL=%q, got %d", tt.envVal, proxyHits.Load())
			}
			if !strings.Contains(stderr.String(), "SIGPAC_BASE_URL") {
				t.Fatalf("expected SIGPAC_BASE_URL error message on stderr, got %q", stderr.String())
			}
		})
	}
}

func TestMainBrokenStdoutPipeExits1InsteadOfSIGPIPE(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGPIPE broken-pipe semantics apply on Unix")
	}
	bin := buildTestBinary(t)

	tests := []struct {
		name  string
		args  []string
		stdin string
	}{
		{name: "version json", args: []string{"version"}},
		{name: "version human", args: []string{"version", "--human"}},
		{name: "help general", args: []string{"help"}},
		{name: "help parcel", args: []string{"help", "parcel"}},
		{name: "mcp ping", args: []string{"mcp"}, stdin: `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			_ = r.Close()
			defer w.Close()

			cmd := exec.Command(bin, tt.args...)
			if tt.stdin != "" {
				cmd.Stdin = strings.NewReader(tt.stdin)
			}
			cmd.Stdout = w
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err = cmd.Run()

			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected exit error on broken stdout pipe, got %v (stderr=%q)", err, stderr.String())
			}
			if exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit code 1 (EPIPE handled), got exit code %d (processState=%v stderr=%q)",
					exitErr.ExitCode(), exitErr.ProcessState, stderr.String())
			}
			if strings.TrimSpace(stderr.String()) == "" {
				t.Fatalf("expected error diagnostics on stderr for broken stdout pipe")
			}
		})
	}
}

func TestMainMCPSIGTERMExitsPromptly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM semantics apply on Unix")
	}
	bin := buildTestBinary(t)

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer inW.Close()

	cmd := exec.Command(bin, "mcp")
	cmd.Stdin = inR
	outR, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = inR.Close()

	// Send one ping and wait for its reply so we know the MCP server loop is active.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	buf := make([]byte, 256)
	readDone := make(chan struct{})
	go func() {
		_, _ = outR.Read(buf)
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("timed out waiting for MCP ping response")
	}

	// Send SIGTERM and verify prompt clean shutdown without hanging on open stdin.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("Signal(SIGTERM): %v", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("expected clean exit 0 on SIGTERM, got %v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("sigpac mcp hung after SIGTERM")
	}
}

func TestMainCLISIGTERMExitsPromptlyDuringBlockedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM semantics apply on Unix")
	}
	bin := buildTestBinary(t)

	// Build a collections response whose JSON AND human-table renderings both exceed 100 KiB
	// so both modes block on an unread 64 KiB stdout pipe.
	var sb strings.Builder
	sb.WriteString(`{"collections":[`)
	pad := strings.Repeat("X", 1500)
	for i := 0; i < 100; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"id":"col_`)
		sb.WriteString(strings.Repeat("a", 5))
		sb.WriteString(`","title":"`)
		sb.WriteString(pad)
		sb.WriteString(`","extent":{"spatial":{"crs":"http://example.invalid/crs/`)
		sb.WriteString(pad)
		sb.WriteString(`"}}}`)
	}
	sb.WriteString(`]}`)
	bigBody := []byte(sb.String())

	served := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bigBody)
		select {
		case served <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "json mode", args: []string{"collections"}},
		{name: "human mode", args: []string{"collections", "--human"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outR, outW, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			defer outR.Close()
			defer outW.Close()

			cmd := exec.Command(bin, tc.args...)
			cmd.Env = append(os.Environ(), "SIGPAC_BASE_URL="+srv.URL)
			cmd.Stdout = outW
			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			_ = outW.Close()

			select {
			case <-served:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("timed out waiting for HTTP response to be served")
			}

			// Give the process a brief moment to block writing to the unread stdout pipe.
			time.Sleep(50 * time.Millisecond)

			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("Signal(SIGTERM): %v", err)
			}

			waitDone := make(chan error, 1)
			go func() {
				waitDone <- cmd.Wait()
			}()

			select {
			case err := <-waitDone:
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("expected non-zero exit after SIGTERM on blocked stdout, got %v (stderr=%q)", err, stderr.String())
				}
				if exitErr.ExitCode() != 1 {
					t.Fatalf("expected exit code 1 on SIGTERM during blocked stdout, got %d (stderr=%q)", exitErr.ExitCode(), stderr.String())
				}
			case <-time.After(1 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("CLI remained alive after SIGTERM with stalled stdout pipe")
			}
		})
	}
}
