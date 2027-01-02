package chatgpt

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Path: filepath.Join(t.TempDir(), "private", "chatgpt.json")}
}

func saveFixture(t *testing.T, s *Store, c credentials) {
	t.Helper()
	if err := s.save(c); err != nil {
		t.Fatal(err)
	}
}

func activeCredentials() credentials {
	return credentials{Version: 1, HostID: "host-fixture", Issuer: issuer, Subject: "subject-fixture", ClientID: "client-fixture", Email: "user@example.invalid", AccessToken: "access-secret", RefreshToken: "refresh-secret", IDToken: "id-secret", Scope: planScope, ExpiresAt: time.Now().Add(time.Hour)}
}

func TestTokenAndStatusDoNotExposeCredentials(t *testing.T) {
	s := fixtureStore(t)
	c := activeCredentials()
	saveFixture(t, s, c)
	token, err := s.Token(t.Context())
	if err != nil || token != c.AccessToken {
		t.Fatalf("unexpected token result: %v", err)
	}
	status, err := s.Status(t.Context())
	if err != nil || !status.SignedIn || status.Email != c.Email || status.Subject != c.Subject || status.ClientID != c.ClientID {
		t.Fatalf("status=%+v error=%v", status, err)
	}
	data, err := json.Marshal(status)
	if err != nil || strings.Contains(string(data), "secret") {
		t.Fatal("status exposed credentials")
	}
	info, err := os.Stat(s.Path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credentials are not owner-only", err)
	}
}

func TestTokenRefreshesOnceAcrossStoresAndRotatesAtomically(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Method != "POST" || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != "client-fixture" || r.Form.Get("refresh_token") != "refresh-secret" || r.Form.Get("resource") != resource || r.Form.Has("scope") {
			t.Error("incorrect refresh form")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"new-access-secret","refresh_token":"new-refresh-secret","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()
	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(-time.Minute)
	saveFixture(t, s, c)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			other := &Store{Path: s.Path, tokenURL: server.URL}
			got, err := other.Token(t.Context())
			if err != nil || got != "new-access-secret" {
				t.Errorf("refresh result error=%v", err)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatalf("refreshes=%d", count.Load())
	}
	next, err := s.load()
	if err != nil || next.RefreshToken != "new-refresh-secret" || next.Scope != planScope || next.ClientID != c.ClientID || next.Subject != c.Subject {
		t.Fatal("rotated credentials were not preserved", err)
	}
}

func TestRefreshFailuresPreserveOrClearTokensWithoutLeaking(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		clear  bool
	}{
		{"network service", 503, `{"error":"server_error","error_description":"refresh-secret"}`, false},
		{"revoked", 400, `{"error":"invalid_grant","error_description":"refresh-secret"}`, true},
		{"invalid client", 400, `{"error":"invalid_client"}`, false},
		{"missing replacement", 200, `{"access_token":"access-secret","token_type":"Bearer","expires_in":3600}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixtureStore(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			s.tokenURL = server.URL
			c := activeCredentials()
			c.ExpiresAt = time.Now().Add(-time.Minute)
			saveFixture(t, s, c)
			got, err := s.Token(t.Context())
			if err == nil || got != "" || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), s.Path) {
				t.Fatalf("unsafe error=%v", err)
			}
			next, err := s.load()
			if err != nil || (next.RefreshToken == "") != tc.clear || next.ClientID != c.ClientID || next.Subject != c.Subject || next.HostID != c.HostID {
				t.Fatal("incorrect failure persistence", err)
			}
		})
	}
}

func TestRefreshPersistsRotatedTokensWhenPlanPermissionIsRemoved(t *testing.T) {
	s := fixtureStore(t)
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(-time.Minute)
	saveFixture(t, s, c)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"access_token":"replacement-access","refresh_token":"replacement-refresh","token_type":"Bearer","expires_in":3600,"scope":"openid"}`))
	}))
	defer server.Close()
	s.tokenURL = server.URL
	if token, err := s.Token(t.Context()); err == nil || token != "" || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("plan use was allowed after permission removal: %v", err)
	}
	next, err := s.load()
	if err != nil || next.RefreshToken != "replacement-refresh" || next.Scope != "openid" || next.signedIn() {
		t.Fatal("revoked permission retained stale rotating token", err)
	}
}

func TestCredentialFailuresAndCanceledLock(t *testing.T) {
	s := fixtureStore(t)
	if _, err := s.Token(t.Context()); err == nil {
		t.Fatal("missing login accepted")
	}
	status, err := s.Status(t.Context())
	if err != nil || status.SignedIn {
		t.Fatal("missing credential status", err)
	}
	saveFixture(t, s, activeCredentials())
	if err := os.Chmod(s.Path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Token(t.Context()); err == nil {
		t.Fatal("insecure credentials accepted")
	}
	if err := os.Chmod(s.Path, 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := (&Store{Path: s.Path}).Token(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock cancellation error=%v", err)
	}
}

func TestLegacyCodexCredentialsAreRejected(t *testing.T) {
	s := fixtureStore(t)
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path, []byte(`{"tokens":{"access_token":"access-secret","refresh_token":"refresh-secret"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Token(t.Context()); err == nil || !strings.Contains(err.Error(), "ChatGPT") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error=%v", err)
	}
}

func TestRefreshDoesNotFollowTokenBearingRedirect(t *testing.T) {
	s := fixtureStore(t)
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(-time.Minute)
	saveFixture(t, s, c)
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.Write([]byte(`{}`))
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	s.tokenURL = server.URL
	if _, err := s.Token(t.Context()); err == nil || strings.Contains(err.Error(), "secret") || redirected.Load() != 0 {
		t.Fatalf("token-bearing redirect followed: requests=%d error=%v", redirected.Load(), err)
	}
	next, err := s.load()
	if err != nil || next.RefreshToken != c.RefreshToken {
		t.Fatal("redirect modified credentials", err)
	}
}

func TestCredentialAndLockSymlinksAreRejected(t *testing.T) {
	for _, suffix := range []string{"", ".lock"} {
		t.Run("symlink"+suffix, func(t *testing.T) {
			s := fixtureStore(t)
			if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte("do-not-touch"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, s.Path+suffix); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Token(t.Context()); err == nil {
				t.Fatal("symlink accepted")
			}
			data, err := os.ReadFile(target)
			info, statErr := os.Stat(target)
			if err != nil || statErr != nil || string(data) != "do-not-touch" || info.Mode().Perm() != 0644 {
				t.Fatal("symlink target modified", err, statErr)
			}
		})
	}
}

func TestWarmTokenRefreshesExpiredAndSkipsFresh(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"warmed-access","refresh_token":"warmed-refresh","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(-time.Minute)
	saveFixture(t, s, c)

	// Multiple concurrent WarmToken calls on an expired credential must deduplicate to 1 refresh.
	for range 4 {
		s.WarmToken(t.Context())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tok, ok, _ := s.tryCachedToken(nil); ok && tok == "warmed-access" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tok, ok, trigger := s.tryCachedToken(nil)
	if !ok || tok != "warmed-access" || trigger {
		t.Fatalf("after WarmToken: ok=%v tok=%q trigger=%v", ok, tok, trigger)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d, want 1", refreshes.Load())
	}

	// Fresh cached token (>10m remaining) must not trigger any further refresh.
	s.WarmToken(t.Context())
	time.Sleep(40 * time.Millisecond)
	if refreshes.Load() != 1 {
		t.Fatalf("unexpected refresh on fresh token: refreshes=%d", refreshes.Load())
	}
}

func TestForceRefreshRotatesUnexpiredAndDeduplicates(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"rotated-access-2","refresh_token":"rotated-refresh-2","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials() // expires in 1h (not expired!)
	saveFixture(t, s, c)

	tok, err := s.ForceRefresh(t.Context(), "access-secret")
	if err != nil || tok != "rotated-access" {
		t.Fatalf("ForceRefresh failed: tok=%q err=%v", tok, err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes=%d, want 1", refreshes.Load())
	}

	// Another caller that also got 401 on the old "access-secret" must reuse
	// "rotated-access" without issuing a duplicate refresh.
	tok2, err := s.ForceRefresh(t.Context(), "access-secret")
	if err != nil || tok2 != "rotated-access" {
		t.Fatalf("deduped ForceRefresh failed: tok=%q err=%v", tok2, err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("expected deduplicated ForceRefresh without extra HTTP call, got refreshes=%d", refreshes.Load())
	}
}

func TestStartRefresherWarmsExpiringTokenImmediately(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"proactive-access","refresh_token":"proactive-refresh","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(5 * time.Minute) // inside 10m proactive lead
	saveFixture(t, s, c)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.StartRefresher(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if tok, ok, _ := s.tryCachedToken(nil); ok && tok == "proactive-access" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	tok, ok, _ := s.tryCachedToken(nil)
	if !ok || tok != "proactive-access" || refreshes.Load() != 1 {
		t.Fatalf("StartRefresher did not warm token: ok=%v tok=%q refreshes=%d", ok, tok, refreshes.Load())
	}
}

func TestExchangeRetriesTransientTransportErrorOnce(t *testing.T) {
	var attempts atomic.Int32
	s := &Store{
		tokenURL: "https://auth.example.invalid/oauth/token",
		HTTP: &http.Client{Transport: authorizationTransportFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return nil, io.EOF
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"ok-access","refresh_token":"ok-refresh","token_type":"Bearer","expires_in":3600}`)),
			}, nil
		})},
	}
	tok, err := s.exchange(t.Context(), map[string][]string{"grant_type": {"refresh_token"}})
	if err != nil || tok.AccessToken != "ok-access" || attempts.Load() != 2 {
		t.Fatalf("exchange retry: tok=%+v err=%v attempts=%d", tok, err, attempts.Load())
	}
}

func TestTryCachedTokenWindowAndAsyncTrigger(t *testing.T) {
	s := fixtureStore(t)
	seed := func(remain time.Duration) {
		c := activeCredentials()
		c.ExpiresAt = time.Now().Add(remain)
		saveFixture(t, s, c)
		s.updateCache(s.Path, c)
		storeCacheMu.Lock()
		if e := storeCaches[s.Path]; e != nil {
			e.bgRefreshing = false
		}
		storeCacheMu.Unlock()
	}

	// 90s remaining (>15s, <10m): serve cached token immediately and trigger async refresh.
	seed(90 * time.Second)
	tok, ok, trigger := s.tryCachedToken(nil)
	if !ok || tok != "access-secret" || !trigger {
		t.Fatalf("90s remaining: ok=%v tok=%q trigger=%v, want true/access-secret/true", ok, tok, trigger)
	}
	// Second concurrent call while bgRefreshing is already true still serves token without duplicate trigger.
	tok, ok, trigger = s.tryCachedToken(nil)
	if !ok || tok != "access-secret" || trigger {
		t.Fatalf("90s remaining (refreshing): ok=%v tok=%q trigger=%v, want true/access-secret/false", ok, tok, trigger)
	}

	// 10s remaining (<=15s): must reject cache and force synchronous refresh.
	seed(10 * time.Second)
	tok, ok, trigger = s.tryCachedToken(nil)
	if ok || tok != "" || trigger {
		t.Fatalf("10s remaining: ok=%v tok=%q trigger=%v, want false/empty/false", ok, tok, trigger)
	}

	// 20m remaining (>=10m): serve cached token without triggering refresh.
	seed(20 * time.Minute)
	tok, ok, trigger = s.tryCachedToken(nil)
	if !ok || tok != "access-secret" || trigger {
		t.Fatalf("20m remaining: ok=%v tok=%q trigger=%v, want true/access-secret/false", ok, tok, trigger)
	}

	// Removing the credentials file must invalidate the cached token immediately.
	if err := os.Remove(s.Path); err != nil {
		t.Fatal(err)
	}
	tok, ok, trigger = s.tryCachedToken(nil)
	if ok || tok != "" || trigger {
		t.Fatalf("after remove: ok=%v tok=%q trigger=%v, want false/empty/false", ok, tok, trigger)
	}
}

func TestRefresherWaitAndBackoffCaps(t *testing.T) {
	if proactiveMaxSleep != 5*time.Minute || proactiveMaxBackoff != 2*time.Minute || proactiveInitialDelay != 500*time.Millisecond || cachedTokenMinRemain != 15*time.Second {
		t.Fatalf("unexpected defaults: sleep=%v backoff=%v delay=%v minRemain=%v",
			proactiveMaxSleep, proactiveMaxBackoff, proactiveInitialDelay, cachedTokenMinRemain)
	}

	// Far expiry is capped at 5m monotonic sleep so NTP jumps cannot oversleep past expiry.
	wait, next := nextRefresherWait(nil, time.Now().Add(time.Hour), time.Minute)
	if wait != 5*time.Minute || next != proactiveMinWait {
		t.Fatalf("far expiry: wait=%v next=%v, want 5m/%v", wait, next, proactiveMinWait)
	}

	// Near expiry floors at proactiveMinWait.
	wait, next = nextRefresherWait(nil, time.Now().Add(5*time.Minute), time.Minute)
	if wait != proactiveMinWait || next != proactiveMinWait {
		t.Fatalf("near expiry: wait=%v next=%v, want %v", wait, next, proactiveMinWait)
	}

	// Error backoff caps at 2m.
	b := proactiveMinWait
	wantWaits := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute}
	for i, want := range wantWaits {
		wait, b = nextRefresherWait(errors.New("transient"), time.Time{}, b)
		if wait != want {
			t.Fatalf("step %d: wait=%v, want %v", i, wait, want)
		}
	}
}

func TestStartRefresherWaitsForNTPSyncBeforeRefreshing(t *testing.T) {
	origNow := nowFunc
	origPoll := clockSyncPollWait
	origInit := proactiveInitialDelay
	defer func() {
		nowFunc = origNow
		clockSyncPollWait = origPoll
		proactiveInitialDelay = origInit
	}()

	var clockSynced atomic.Bool
	var polls atomic.Int32
	nowFunc = func() time.Time {
		polls.Add(1)
		if !clockSynced.Load() {
			return time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC)
		}
		return time.Now()
	}
	clockSyncPollWait = 15 * time.Millisecond
	proactiveInitialDelay = 5 * time.Millisecond

	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"post-ntp-access","refresh_token":"post-ntp-refresh","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	// Use an expired credential file; while clockSynced == false (1970) StartRefresher
	// must NEVER touch it or enter a 5-minute sleep.
	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(-time.Hour)
	saveFixture(t, s, c)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.StartRefresher(ctx)

	// Wait for at least 3 pre-NTP polls: zero refreshes and nothing cached as valid.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && polls.Load() < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	if polls.Load() < 3 {
		t.Fatalf("expected >=3 pre-NTP clock polls, got %d", polls.Load())
	}
	if refreshes.Load() != 0 {
		t.Fatalf("StartRefresher refreshed before NTP clock sync: refreshes=%d", refreshes.Load())
	}

	// Simulate NTP jump to current wall time: StartRefresher must wake on the next
	// 15ms poll and refresh the expired credential immediately.
	clockSynced.Store(true)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && refreshes.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("StartRefresher did not refresh after NTP clock jump: refreshes=%d", refreshes.Load())
	}
}

func TestExchangeRetriesResponseHeaderTimeout(t *testing.T) {
	for _, msg := range []string{
		"http2: timeout awaiting response headers",
		"net/http: timeout awaiting response headers",
	} {
		t.Run(msg, func(t *testing.T) {
			if !isTransientExchangeErr(errors.New(msg)) {
				t.Fatalf("isTransientExchangeErr(%q) = false, want true", msg)
			}
			var attempts atomic.Int32
			s := &Store{
				tokenURL: "https://auth.example.invalid/oauth/token",
				HTTP: &http.Client{Transport: authorizationTransportFunc(func(r *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return nil, errors.New(msg)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"ok-access","refresh_token":"ok-refresh","token_type":"Bearer","expires_in":3600}`)),
					}, nil
				})},
			}
			tok, err := s.exchange(t.Context(), map[string][]string{"grant_type": {"refresh_token"}})
			if err != nil || tok.AccessToken != "ok-access" || attempts.Load() != 2 {
				t.Fatalf("exchange retry: tok=%+v err=%v attempts=%d", tok, err, attempts.Load())
			}
		})
	}
}

func TestRefreshRejectedConcurrentRotationAndAccountBoundary(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"rotated-once","refresh_token":"rotated-ref","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	saveFixture(t, s, c)

	// Warm the cache with access-secret.
	tok, err := s.Token(t.Context())
	if err != nil || tok != "access-secret" {
		t.Fatalf("warm Token: tok=%q err=%v", tok, err)
	}

	// First 401 caller refreshes access-secret -> rotated-once.
	tok1, err := s.RefreshRejected(t.Context(), "access-secret")
	if err != nil || tok1 != "rotated-once" {
		t.Fatalf("first RefreshRejected: tok=%q err=%v", tok1, err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes=%d, want 1", refreshes.Load())
	}

	// Concurrent second 401 caller with the same old access-secret receives
	// the freshly rotated token instead of failing with "credentials changed".
	tok2, err := s.RefreshRejected(t.Context(), "access-secret")
	if err != nil || tok2 != "rotated-once" {
		t.Fatalf("concurrent RefreshRejected: tok=%q err=%v", tok2, err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("expected no duplicate refresh, got %d", refreshes.Load())
	}

	// If another account replaced credentials on disk while cached entry held
	// subject-fixture, RefreshRejected must refuse cross-account token reuse.
	other := activeCredentials()
	other.Subject = "different-subject"
	other.AccessToken = "other-account-token"
	if err := s.saveFile(other); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RefreshRejected(t.Context(), "rotated-once"); err == nil || got != "" {
		t.Fatalf("cross-account RefreshRejected succeeded unexpectedly: tok=%q err=%v", got, err)
	}
}

func TestTokenCacheNoThrashAcrossTwoMinuteWindow(t *testing.T) {
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-access","refresh_token":"fresh-refresh","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	s := fixtureStore(t)
	s.tokenURL = server.URL
	c := activeCredentials()
	c.ExpiresAt = time.Now().Add(90 * time.Second)
	saveFixture(t, s, c)

	// Populate cache via initial Token call (90s > 1m refresh threshold).
	tok, err := s.Token(t.Context())
	if err != nil || tok != "access-secret" {
		t.Fatalf("initial Token(90s): tok=%q err=%v", tok, err)
	}
	// Subsequent calls inside the 2m..1m window must hit cache (no sync lock thrash)
	// and trigger at most 1 background refresh to fresh-access.
	for range 5 {
		got, err := s.Token(t.Context())
		if err != nil || (got != "access-secret" && got != "fresh-access") {
			t.Fatalf("Token in 90s window: got=%q err=%v", got, err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && refreshes.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes=%d, want 1", refreshes.Load())
	}
}

func BenchmarkStoreTokenCached(b *testing.B) {
	s := &Store{Path: filepath.Join(b.TempDir(), "private", "chatgpt.json")}
	if err := s.save(activeCredentials()); err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	if _, err := s.Token(ctx); err != nil {
		b.Skipf("platform does not support private store: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		tok, err := s.Token(ctx)
		if err != nil || tok == "" {
			b.Fatal(err)
		}
	}
}
