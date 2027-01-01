package main

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/wire"
)

func TestDiagnosticLogBoundsAndIncrementalReads(t *testing.T) {
	l := newDiagnosticLog(16)
	_, _ = l.Write([]byte("one\n"))
	first := l.snapshot(0)
	if first.Text != "one\n" || first.Cursor != 4 {
		t.Fatalf("first snapshot: %+v", first)
	}
	_, _ = l.Write([]byte("two\n"))
	if got := l.snapshot(first.Cursor); got.Text != "two\n" || got.Reset {
		t.Fatalf("incremental snapshot: %+v", got)
	}
	_, _ = l.Write([]byte("three\nfour\nfive\n"))
	if got := l.snapshot(0); got.Text != "three\nfour\nfive\n" || !got.Reset || got.Cursor != 24 {
		t.Fatalf("bounded snapshot: %+v", got)
	}
	if got := l.snapshot(25); !got.Reset || got.Text != "three\nfour\nfive\n" {
		t.Fatalf("stale cursor after restart: %+v", got)
	}
	_, _ = l.Write([]byte("a line longer than the entire buffer\nlast\n"))
	if got := l.snapshot(0); len(got.Text) > 16 || !strings.HasSuffix(got.Text, "last\n") {
		t.Fatalf("oversized write escaped bound: %+v", got)
	}
}

func TestDiagnosticPacketEviction(t *testing.T) {
	var p diagnosticPackets
	raw := bytes.Repeat([]byte{'x'}, packetBytesLimit/2)
	first := p.add(raw, wire.ClientToServer)
	raw[0] = 'y'
	second := p.add(raw, wire.ServerToClient)
	if pkt, ok := p.get(first); !ok || pkt.data[0] != 'x' {
		t.Fatal("retained packet aliases the caller's buffer")
	}
	if id := p.add(make([]byte, packetBytesLimit+1), wire.ClientToServer); id != 0 {
		t.Fatal("oversized packet retained")
	}
	p.add([]byte("new"), wire.ClientToServer)
	if _, ok := p.get(first); ok {
		t.Fatal("byte limit did not evict the oldest packet")
	}
	if pkt, ok := p.get(second); !ok || pkt.direction != wire.ServerToClient || pkt.data[0] != 'y' {
		t.Fatal("incorrect packet after byte eviction")
	}
	for range len(p.entries) {
		p.add([]byte{1}, wire.ServerToClient)
	}
	if _, ok := p.get(second); ok || p.size != len(p.entries) {
		t.Fatal("entry limit failed to evict small packets")
	}
}

func TestDiagnosticPacketEndpoint(t *testing.T) {
	l := newDiagnosticLog(1024)
	// Server StreamControl with MessageId "private" in an AAPI envelope.
	raw := append([]byte("AAPI"), []byte{0x12, 9, 0x12, 7, 'p', 'r', 'i', 'v', 'a', 't', 'e'}...)
	id := l.packets.add(raw, wire.ServerToClient)
	slog.New(slog.NewJSONHandler(l, nil)).Info("frame", "event", "StreamControl", "packet_id", id)
	mux := http.NewServeMux()
	registerDiagnostics(mux, l, func() map[string]any { return nil })
	for _, path := range []string{"/diagnostics/logs", "/diagnostics/download"} {
		res := diagnosticRequest(mux, path)
		if strings.Contains(res.Body.String(), "private") || !strings.Contains(res.Body.String(), "packet_id") {
			t.Fatalf("bad summary for %s: %s", path, res.Body)
		}
	}
	path := "/diagnostics/logs/" + strconv.FormatUint(id, 10)
	res := diagnosticRequest(mux, path+"?run="+l.run)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"StreamControl":{"MessageId":"private"}`) || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("bad details: %d %s", res.Code, res.Body)
	}
	for _, old := range []string{path, path + "?run=previous", "/diagnostics/logs/99?run=" + l.run} {
		if res := diagnosticRequest(mux, old); res.Code != http.StatusGone {
			t.Fatalf("%s: got %d, want 410", old, res.Code)
		}
	}
}

func TestDiagnosticLogConcurrentWriters(t *testing.T) {
	l := newDiagnosticLog(1024)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				_, _ = l.Write([]byte("entry\n"))
				_ = l.snapshot(0)
			}
		})
	}
	wg.Wait()
	got := l.snapshot(0)
	if len(got.Text) > 1024 || got.Cursor != 4800 || !got.Reset {
		t.Fatalf("concurrent snapshot: %+v", got)
	}
}

func diagnosticRequest(mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "http://localhost:18443"+path, nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestDiagnosticsExposeLoggerAndLiveStateWithoutReadingConfig(t *testing.T) {
	l := newDiagnosticLog(1024)
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(io.Discard, l), nil))
	logger.Info("RTSP SETUP parameters timing=PTP")
	connected := false
	mux := http.NewServeMux()
	registerDiagnostics(mux, l, func() map[string]any {
		return map[string]any{"connected": connected, "state": "running"}
	})
	response := diagnosticRequest(mux, "/diagnostics/logs")
	var first diagnosticSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &first); err != nil || response.Code != 200 {
		t.Fatalf("response=%s error=%v", response.Body, err)
	}
	if !strings.Contains(first.Text, "RTSP SETUP parameters") || first.AirPlay["connected"] != false || first.Run == "" {
		t.Fatalf("missing log or live state: %+v", first)
	}
	connected = true
	logger.Info("RTSP response status=200")
	response = diagnosticRequest(mux, "/diagnostics/logs?run="+first.Run+"&after="+strconv.FormatInt(first.Cursor, 10))
	var next diagnosticSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(next.Text, "SETUP parameters") || !strings.Contains(next.Text, "response status=200") || next.AirPlay["connected"] != true {
		t.Fatalf("incremental response or live status lost: %+v", next)
	}
	response = diagnosticRequest(mux, "/diagnostics/logs?run=previous-process&after="+strconv.FormatInt(next.Cursor, 10))
	if !strings.Contains(response.Body.String(), "SETUP parameters") {
		t.Fatalf("new process did not reset cursor: %s", response.Body)
	}
	response = diagnosticRequest(mux, "/diagnostics/download")
	if response.Code != 200 || !strings.Contains(response.Header().Get("Content-Disposition"), ".txt") || !strings.Contains(response.Body.String(), "RTSP SETUP parameters") || !strings.Contains(response.Body.String(), `"connected":true`) {
		t.Fatalf("download is missing logs or metadata: %s %s", response.Header(), response.Body)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("diagnostics may be cached")
	}
}

func TestDiagnosticsRequireLoopbackAndLocalBrowserHost(t *testing.T) {
	mux := http.NewServeMux()
	registerDiagnostics(mux, newDiagnosticLog(1024), func() map[string]any { return nil })
	for _, path := range []string{"/diagnostics/", "/diagnostics/logs", "/diagnostics/logs/1?run=test", "/diagnostics/download", "/diagnostics/app.js"} {
		for _, tc := range []struct{ remote, host, fetchSite string }{
			{"192.0.2.2:12345", "localhost:18443", ""},
			{"127.0.0.1:12345", "attacker.example:18443", ""},
			{"127.0.0.1:12345", "localhost:18443", "cross-site"},
		} {
			req := httptest.NewRequest("GET", "http://"+tc.host+path, nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != 403 {
				t.Errorf("%s %+v: got %d", path, tc, w.Code)
			}
		}
	}
	for _, host := range []string{"localhost:18443", "127.0.0.1:18443", "[::1]:18443"} {
		req := httptest.NewRequest("GET", "http://"+host+"/diagnostics/", nil)
		req.RemoteAddr = "[::1]:12345"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("loopback %s rejected: %d", host, w.Code)
		}
	}
}

func TestDiagnosticsPreserveMarkupAsLogText(t *testing.T) {
	const entry = "<example> & details"
	logs := newDiagnosticLog(256)
	_, _ = io.WriteString(logs, entry)
	mux := http.NewServeMux()
	registerDiagnostics(mux, logs, func() map[string]any { return nil })

	response := diagnosticRequest(mux, "/diagnostics/logs")
	var snapshot diagnosticSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil || snapshot.Text != entry {
		t.Fatalf("log text = %q, %v", snapshot.Text, err)
	}
	if strings.Contains(response.Body.String(), "<") || response.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("expected HTML-escaped JSON and nosniff")
	}
	response = diagnosticRequest(mux, "/diagnostics/download")
	if response.Header().Get("Content-Type") != "text/plain; charset=utf-8" || !strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment;") || !strings.HasSuffix(response.Body.String(), entry) {
		t.Fatal("download must preserve original log text as a plain text attachment")
	}
}

func TestDiagnosticLogCircularWrapPreservesExactLines(t *testing.T) {
	l := newDiagnosticLog(20)
	for i := range 10 {
		_, _ = l.Write([]byte("line" + strconv.Itoa(i) + "\n"))
	}
	got := l.snapshot(0)
	if !got.Truncated || got.Cursor != 60 {
		t.Fatalf("unexpected ring metadata: %+v", got)
	}
	if got.Text != "line7\nline8\nline9\n" {
		t.Fatalf("circular wrap corrupted lines: %q", got.Text)
	}
	_, _ = l.Write([]byte("line10\n"))
	inc := l.snapshot(got.Cursor)
	if inc.Reset || inc.Text != "line10\n" {
		t.Fatalf("incremental read after wrap failed: %+v", inc)
	}
}

func TestDiagnosticsTuningEndpoint(t *testing.T) {
	tuning := &bridge.RuntimeTuning{}
	tuning.StreamingTTS.Store(true)
	tuning.SmartWebSearch.Store(true)
	mux := http.NewServeMux()
	registerDiagnosticsAPI(mux, diagnosticControl{Tuning: tuning})

	if tuning.SearchCues.Load() {
		t.Fatal("search_cues must default to false")
	}
	req := httptest.NewRequest("POST", "http://localhost:2704/diagnostics/api/tuning", strings.NewReader(`{"streaming_tts":false,"auto_whisper":true,"search_cues":true}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tuning update failed: %d %s", w.Code, w.Body.String())
	}
	if tuning.StreamingTTS.Load() || !tuning.SmartWebSearch.Load() || !tuning.AutoWhisper.Load() || !tuning.SearchCues.Load() {
		t.Fatalf("tuning flags not updated cleanly: stream=%v ws=%v whisper=%v cues=%v", tuning.StreamingTTS.Load(), tuning.SmartWebSearch.Load(), tuning.AutoWhisper.Load(), tuning.SearchCues.Load())
	}
}

func TestDiagnosticsLogsIdleShortCircuitsWithoutAirPlayStatus(t *testing.T) {
	l := newDiagnosticLog(1024)
	_, _ = l.Write([]byte("line1\n"))
	var statusCalls atomic.Int32
	mux := http.NewServeMux()
	registerDiagnostics(mux, l, func() map[string]any {
		statusCalls.Add(1)
		return map[string]any{"enabled": true, "state": "stopped"}
	})

	firstResp := diagnosticRequest(mux, "/diagnostics/logs")
	var first diagnosticSnapshot
	if err := json.Unmarshal(firstResp.Body.Bytes(), &first); err != nil || firstResp.Code != http.StatusOK {
		t.Fatalf("first: %d %s %v", firstResp.Code, firstResp.Body, err)
	}
	if statusCalls.Load() != 1 {
		t.Fatalf("expected 1 status call on initial load, got %d", statusCalls.Load())
	}

	// Idle poll with matching run & cursor must skip status() (airPlayHealth).
	idleResp := diagnosticRequest(mux, "/diagnostics/logs?run="+first.Run+"&after="+strconv.FormatInt(first.Cursor, 10))
	var idle diagnosticSnapshot
	if err := json.Unmarshal(idleResp.Body.Bytes(), &idle); err != nil || idleResp.Code != http.StatusOK {
		t.Fatalf("idle: %d %s %v", idleResp.Code, idleResp.Body, err)
	}
	if idle.Reset || idle.Text != "" || idle.Cursor != first.Cursor || idle.Run != first.Run {
		t.Fatalf("unexpected idle snapshot: %+v", idle)
	}
	if statusCalls.Load() != 1 {
		t.Fatalf("idle poll called status() %d times, want 0 additional calls", statusCalls.Load()-1)
	}
}

func TestDiagnosticsStaticAssetsHaveETagAnd304(t *testing.T) {
	mux := http.NewServeMux()
	registerDiagnostics(mux, newDiagnosticLog(1024), func() map[string]any { return nil })

	first := diagnosticRequest(mux, "/diagnostics/app.js")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" || first.Header().Get("Last-Modified") == "" || first.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing ETag/Last-Modified/no-store: code=%d headers=%v", first.Code, first.Header())
	}
	index := diagnosticRequest(mux, "/diagnostics/")
	if index.Code != http.StatusOK || index.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diagnostics index missing no-store: code=%d headers=%v", index.Code, index.Header())
	}

	req := httptest.NewRequest("GET", "http://localhost:18443/diagnostics/app.js", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("If-None-Match", etag)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("expected 304 Not Modified, got %d len=%d", w.Code, w.Body.Len())
	}
}

type blockingWriter struct {
	block chan struct{}
	mu    sync.Mutex
	buf   bytes.Buffer
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.block
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func TestAsyncWriterNonBlockingAndDrains(t *testing.T) {
	dst := &blockingWriter{block: make(chan struct{})}
	w := newAsyncWriter(dst, 4)

	start := time.Now()
	for range 32 {
		if _, err := w.Write([]byte("record\n")); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("asyncWriter blocked on full channel: %v", time.Since(start))
	}
	close(dst.block)
	_ = w.Close()

	dst.mu.Lock()
	got := dst.buf.String()
	dst.mu.Unlock()
	if !strings.Contains(got, "record\n") {
		t.Fatalf("expected drained records, got %q", got)
	}
}
