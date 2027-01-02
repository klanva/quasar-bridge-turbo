package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/update"
)

var diagnosticsBootTime = time.Now().UTC().Truncate(time.Second)

//go:embed diagnostics.html
var diagnosticsHTML string

//go:embed diagnostics.js
var diagnosticsJS string

//go:embed diagnostics_routing.js
var routingJS string

//go:embed diagnostics_commands.js
var commandsJS string

//go:embed diagnostics_plugins.js
var pluginsJS string

//go:embed diagnostics_account.js
var accountJS string

//go:embed diagnostics_theme.js
var themeJS string

//go:embed diagnostics.css
var diagnosticsCSS string

// diagnosticLog retains a bounded circular tail of the same JSON records sent to stderr.
// It never opens configuration, identity or conversation-history files.
type diagnosticLog struct {
	mu      sync.Mutex
	buf     []byte
	head    int
	size    int
	limit   int
	cursor  int64
	run     string
	partial bool
	packets diagnosticPackets
}

func newDiagnosticLog(limit int) *diagnosticLog {
	if limit <= 0 {
		limit = 128 << 10
	}
	return &diagnosticLog{limit: limit, buf: make([]byte, limit), run: strconv.FormatInt(time.Now().UnixNano(), 36)}
}

func (l *diagnosticLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	l.cursor += int64(n)
	if n >= l.limit {
		if n > l.limit {
			l.partial = p[n-l.limit-1] != '\n'
		} else if l.size > 0 {
			last := (l.head - 1 + l.limit) % l.limit
			l.partial = l.buf[last] != '\n'
		}
		copy(l.buf, p[n-l.limit:])
		l.head = 0
		l.size = l.limit
		return n, nil
	}
	if excess := l.size + n - l.limit; excess > 0 {
		startPos := (l.head - l.size + l.limit) % l.limit
		l.partial = l.buf[(startPos+excess-1)%l.limit] != '\n'
		l.size = l.limit
	} else {
		l.size += n
	}
	first := copy(l.buf[l.head:], p)
	if first < n {
		copy(l.buf, p[first:])
	}
	l.head = (l.head + n) % l.limit
	return n, nil
}

type diagnosticSnapshot struct {
	Run       string         `json:"run"`
	Cursor    int64          `json:"cursor"`
	Reset     bool           `json:"reset"`
	Truncated bool           `json:"truncated"`
	Text      string         `json:"text"`
	Version   string         `json:"version"`
	AirPlay   map[string]any `json:"airplay,omitempty"`
}

func (l *diagnosticLog) checkIdle(after int64) (truncated, idle bool) {
	l.mu.Lock()
	idle = after == l.cursor
	truncated = l.cursor > int64(l.size)
	l.mu.Unlock()
	return truncated, idle
}

func (l *diagnosticLog) snapshot(after int64) diagnosticSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	start := l.cursor - int64(l.size)
	reset := after < start || after > l.cursor
	if reset {
		after = start
	}
	skip := int(after - start)
	avail := l.size - skip
	var data []byte
	if avail > 0 {
		data = make([]byte, avail)
		pos := (l.head - l.size + skip + l.limit*2) % l.limit
		first := copy(data, l.buf[pos:])
		if first < avail {
			copy(data[first:], l.buf[:avail-first])
		}
	}
	if l.partial && after == start {
		// An overwritten record must not appear as a complete JSON entry.
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	return diagnosticSnapshot{Run: l.run, Cursor: l.cursor, Reset: reset, Truncated: start > 0, Text: string(data)}
}

func localDiagnostics(next http.HandlerFunc) http.HandlerFunc {
	return diagnosticsAccess(nil, next)
}

type diagnosticAsset struct {
	path, contentType, body, etag string
}

var diagnosticAssets = sync.OnceValue(func() []diagnosticAsset {
	assets := []diagnosticAsset{
		{path: "/diagnostics/{$}", contentType: "text/html; charset=utf-8", body: diagnosticsHTML},
		{path: "/diagnostics/app.js", contentType: "text/javascript; charset=utf-8", body: diagnosticsJS},
		{path: "/diagnostics/routing.js", contentType: "text/javascript; charset=utf-8", body: routingJS},
		{path: "/diagnostics/commands.js", contentType: "text/javascript; charset=utf-8", body: commandsJS},
		{path: "/diagnostics/plugins.js", contentType: "text/javascript; charset=utf-8", body: pluginsJS},
		{path: "/diagnostics/account.js", contentType: "text/javascript; charset=utf-8", body: accountJS},
		{path: "/diagnostics/callback.js", contentType: "text/javascript; charset=utf-8", body: callbackJS},
		{path: "/diagnostics/theme.js", contentType: "text/javascript; charset=utf-8", body: themeJS},
		{path: "/diagnostics/app.css", contentType: "text/css; charset=utf-8", body: diagnosticsCSS},
	}
	for i := range assets {
		sum := sha256.Sum256([]byte(assets[i].body))
		assets[i].etag = `"` + hex.EncodeToString(sum[:8]) + `"`
	}
	return assets
})

func registerDiagnostics(mux *http.ServeMux, logs *diagnosticLog, status func() map[string]any, network ...func() bool) {
	var access func() bool
	if len(network) > 0 {
		access = network[0]
	}
	guard := func(next http.HandlerFunc) http.HandlerFunc { return diagnosticsAccess(access, next) }
	mux.HandleFunc("GET /diagnostics", guard(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/diagnostics/", http.StatusTemporaryRedirect)
	}))
	for _, asset := range diagnosticAssets() {
		mux.HandleFunc("GET "+asset.path, guard(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", asset.etag)
			w.Header().Set("Content-Type", asset.contentType)
			http.ServeContent(w, r, asset.path, diagnosticsBootTime, strings.NewReader(asset.body))
		}))
	}
	mux.HandleFunc("GET /diagnostics/logs", guard(func(w http.ResponseWriter, r *http.Request) {
		sameRun := r.URL.Query().Get("run") == logs.run
		after := int64(0)
		hasAfter := false
		if sameRun {
			if value := r.URL.Query().Get("after"); value != "" {
				var err error
				after, err = strconv.ParseInt(value, 10, 64)
				if err != nil || after < 0 {
					http.Error(w, "Invalid log cursor", http.StatusBadRequest)
					return
				}
				hasAfter = true
			}
		}
		if sameRun && hasAfter {
			if truncated, idle := logs.checkIdle(after); idle {
				writeDiagnosticJSON(w, http.StatusOK, diagnosticSnapshot{
					Run:       logs.run,
					Cursor:    after,
					Truncated: truncated,
					Version:   update.Version,
				})
				return
			}
		}
		snapshot := logs.snapshot(after)
		snapshot.Version, snapshot.AirPlay = update.Version, status()
		writeDiagnosticJSON(w, http.StatusOK, snapshot)
	}))
	mux.HandleFunc("GET /diagnostics/logs/{id}", guard(logs.packetDetails))
	mux.HandleFunc("GET /diagnostics/download", guard(func(w http.ResponseWriter, r *http.Request) {
		snapshot := logs.snapshot(0)
		state, _ := json.Marshal(status())
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="quasar-bridge-diagnostics-`+time.Now().UTC().Format("20060102-150405")+`.txt"`)
		header := fmt.Sprintf("Quasar Bridge diagnostics\nVersion: %s\nCaptured: %s\nLog truncated: %t\nAirPlay: %s\n\n", update.Version, time.Now().UTC().Format(time.RFC3339), snapshot.Truncated, state)
		_, _ = io.WriteString(w, header)
		_, _ = io.WriteString(w, snapshot.Text)
	}))
}
