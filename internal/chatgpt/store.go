// Package chatgpt authorizes a local Bridge installation to use a ChatGPT plan.
package chatgpt

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http2"
)

const (
	issuer             = "https://auth.openai.com"
	resource           = "https://api.openai.com/v1"
	planScope          = "chatgpt.tokens.use.direct"
	dynamicClient      = "dynamic_agent_client"
	maxCredentialBytes = 1 << 20
)

// Store keeps one account registration. Select another file to use a different
// account or workspace. The file is independent of Codex's authentication cache.
type Store struct {
	Path string
	HTTP *http.Client

	// Test endpoints are deliberately not configurable through the application.
	authorizeURL string
	tokenURL     string
	jwksURL      string
	revokeURL    string
}

type tokenCacheEntry struct {
	cached        credentials
	cachedModTime time.Time
	cachedSize    int64
	cachedValid   bool
	bgRefreshing  bool
	lockSem       chan struct{}
}

var (
	storeCacheMu sync.RWMutex
	storeCaches  = map[string]*tokenCacheEntry{}

	proactiveRefreshLead  = 10 * time.Minute
	proactiveMinWait      = 30 * time.Second
	proactiveMaxSleep     = 5 * time.Minute
	proactiveMaxBackoff   = 2 * time.Minute
	proactiveInitialDelay = 500 * time.Millisecond
	cachedTokenMinRemain  = 15 * time.Second
	clockSyncPollWait     = 500 * time.Millisecond
	nowFunc               = time.Now
)

func tokenCacheFor(path string) *tokenCacheEntry {
	e := storeCaches[path]
	if e == nil {
		e = &tokenCacheEntry{lockSem: make(chan struct{}, 1)}
		storeCaches[path] = e
	}
	return e
}

func (s *Store) lockInProc(ctx context.Context, path string) (func(), error) {
	storeCacheMu.Lock()
	sem := tokenCacheFor(path).lockSem
	storeCacheMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("ChatGPT credential lock: %w", ctx.Err())
	}
}
type credentials struct {
	Version      int       `json:"version"`
	HostID       string    `json:"ext_agent_host_id"`
	Issuer       string    `json:"issuer,omitempty"`
	Subject      string    `json:"subject,omitempty"`
	Email        string    `json:"email,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	AccessToken  string    `json:"access_token,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
}

// Status contains no access, refresh, or ID tokens. Expiry does not imply sign-out:
// an expired access token may still be renewed when the next request is made.
type Status struct {
	SignedIn  bool      `json:"signed_in"`
	Email     string    `json:"email,omitempty"`
	Subject   string    `json:"subject,omitempty"`
	ClientID  string    `json:"client_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func DefaultPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", errors.New("cannot locate ChatGPT credential directory; set llm_chatgpt_auth_file")
	}
	return filepath.Join(base, "quasar-bridge", "chatgpt.json"), nil
}

func (s *Store) filename() (string, error) {
	if s.Path != "" {
		return s.Path, nil
	}
	return DefaultPath()
}

func (s *Store) load() (credentials, error) {
	path, err := s.filename()
	if err != nil {
		return credentials{}, err
	}
	f, err := openPrivate(path, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return credentials{}, os.ErrNotExist
		}
		return credentials{}, errors.New("cannot read protected ChatGPT credentials")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return credentials{}, errors.New("ChatGPT credentials must be a regular owner-only file (chmod 600)")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	var c credentials
	if err != nil || len(raw) > maxCredentialBytes || json.Unmarshal(raw, &c, json.RejectUnknownMembers(true)) != nil || c.Version != 1 || c.HostID == "" {
		return credentials{}, errors.New("invalid Bridge ChatGPT credentials; sign in with -chatgpt-auth login (Codex auth.json is not supported)")
	}
	return c, nil
}

func (s *Store) saveFile(c credentials) error {
	path, err := s.filename()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0700) != nil {
		return errors.New("cannot create ChatGPT credential directory")
	}
	body, err := json.Marshal(c)
	if err != nil {
		return errors.New("cannot encode ChatGPT credentials")
	}
	f, err := os.CreateTemp(dir, ".chatgpt-*")
	if err != nil {
		return errors.New("cannot save ChatGPT credentials")
	}
	temporary := f.Name()
	defer os.Remove(temporary)
	if _, err = f.Write(body); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(temporary, path) != nil {
		return errors.New("cannot save ChatGPT credentials")
	}
	return nil
}

func (s *Store) save(c credentials) error {
	if err := s.saveFile(c); err != nil {
		return err
	}
	s.invalidateCache()
	return nil
}

// InvalidateCache clears the in-memory access token cache (e.g. after HTTP 401).
func (s *Store) InvalidateCache() {
	s.invalidateCache()
}

func (s *Store) invalidateCache() {
	path, err := s.filename()
	if err != nil || path == "" {
		return
	}
	storeCacheMu.Lock()
	if e := storeCaches[path]; e != nil {
		e.cachedValid = false
		e.cached = credentials{}
	}
	storeCacheMu.Unlock()
}

func (s *Store) updateCache(path string, c credentials) {
	if path == "" {
		return
	}
	modTime, size, ok := statPrivate(path)
	if !ok {
		return
	}
	storeCacheMu.Lock()
	e := tokenCacheFor(path)
	e.cached = c
	e.cachedModTime = modTime
	e.cachedSize = size
	e.cachedValid = true
	storeCacheMu.Unlock()
}

func (s *Store) tryCachedToken(account *Status) (token string, ok bool, triggerRefresh bool) {
	path, err := s.filename()
	if err != nil || path == "" {
		return "", false, false
	}
	storeCacheMu.RLock()
	e := storeCaches[path]
	if e == nil || !e.cachedValid {
		storeCacheMu.RUnlock()
		return "", false, false
	}
	cachedModTime := e.cachedModTime
	cachedSize := e.cachedSize
	c := e.cached
	bgRefreshing := e.bgRefreshing
	storeCacheMu.RUnlock()

	modTime, size, statOK := statPrivate(path)
	if !statOK || !cachedModTime.Equal(modTime) || cachedSize != size {
		return "", false, false
	}
	if !c.signedIn() {
		return "", false, false
	}
	if account != nil && (account.Subject != c.Subject || account.ClientID != c.ClientID) {
		return "", false, false
	}
	remaining := time.Until(c.ExpiresAt)
	if remaining <= cachedTokenMinRemain {
		return "", false, false
	}
	if remaining < proactiveRefreshLead && !bgRefreshing {
		storeCacheMu.Lock()
		if cur := storeCaches[path]; cur != nil && cur.cachedValid && !cur.bgRefreshing {
			cur.bgRefreshing = true
			triggerRefresh = true
		}
		storeCacheMu.Unlock()
	}
	return c.AccessToken, true, triggerRefresh
}

func hasPlanScope(scope string) bool {
	for item := range strings.FieldsSeq(scope) {
		if item == planScope {
			return true
		}
	}
	return false
}

func (c credentials) signedIn() bool {
	return c.Issuer == issuer && c.Subject != "" && c.ClientID != "" && c.ClientID != dynamicClient && c.AccessToken != "" && c.RefreshToken != "" && hasPlanScope(c.Scope)
}

func (c *credentials) clearTokens() {
	c.AccessToken, c.RefreshToken, c.IDToken, c.Scope = "", "", "", ""
	c.ExpiresAt = time.Time{}
}

// Status reads the last atomically saved credentials without acquiring a writer
// lock, creating files, or refreshing the session.
func (s *Store) Status(ctx context.Context) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	c, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, err
	}
	return Status{SignedIn: c.signedIn(), Email: c.Email, Subject: c.Subject, ClientID: c.ClientID, ExpiresAt: c.ExpiresAt}, nil
}

// Token reloads credentials under an interprocess lock and rotates near-expiry
// tokens once, including when Bridge diagnostics and the daemon run together.
func (s *Store) Token(ctx context.Context) (string, error) {
	return s.TokenForAccount(ctx, nil)
}

// ForceRefresh rotates credentials after the server rejects rejectedToken
// (e.g. HTTP 401). Under lock, if another goroutine or process already rotated
// past rejectedToken and the loaded token is not near expiry, it returns the
// newer token without issuing a duplicate refresh.
func (s *Store) ForceRefresh(ctx context.Context, rejectedToken string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.invalidateCache()
	return s.refreshLocked(ctx, nil, time.Minute, rejectedToken, true, false)
}

// RefreshRejected rotates credentials after the server rejects rejected
// (e.g. HTTP 401). If another goroutine or process concurrently rotated the
// same account past rejected to a fresh valid token, return that newer token
// instead of failing. Never return credentials from a different account login.
func (s *Store) RefreshRejected(ctx context.Context, rejected string) (string, error) {
	if rejected == "" {
		return "", errors.New("missing rejected token")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var account *Status
	if path, err := s.filename(); err == nil && path != "" {
		storeCacheMu.RLock()
		if e := storeCaches[path]; e != nil && e.cachedValid && e.cached.AccessToken == rejected && e.cached.Subject != "" && e.cached.ClientID != "" {
			account = &Status{Subject: e.cached.Subject, ClientID: e.cached.ClientID}
		}
		storeCacheMu.RUnlock()
	}
	return s.refreshLocked(ctx, account, time.Minute, rejected, true, true)
}

func nextRefresherWait(err error, expiresAt time.Time, backoff time.Duration) (wait, nextBackoff time.Duration) {
	return nextRefresherWaitWithNow(err, expiresAt, backoff, nowFunc)
}

func nextRefresherWaitWithNow(err error, expiresAt time.Time, backoff time.Duration, nowFn func() time.Time) (wait, nextBackoff time.Duration) {
	if err == nil {
		wait = expiresAt.Sub(nowFn()) - proactiveRefreshLead
		if wait < proactiveMinWait {
			wait = proactiveMinWait
		}
		if proactiveMaxSleep > 0 && wait > proactiveMaxSleep {
			wait = proactiveMaxSleep
		}
		return wait, proactiveMinWait
	}
	if backoff > proactiveMaxBackoff {
		backoff = proactiveMaxBackoff
	}
	wait = backoff
	nextBackoff = backoff * 2
	if nextBackoff > proactiveMaxBackoff {
		nextBackoff = proactiveMaxBackoff
	}
	return wait, nextBackoff
}

// StartRefresher loads and warms the token immediately, then sleeps on a single
// timer until ExpiresAt - 10m (capped to proactiveMaxSleep with bounded backoff
// on error) so wake-up turns incur zero OAuth latency even across NTP clock jumps.
func (s *Store) StartRefresher(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	initDelay := proactiveInitialDelay
	pollWait := clockSyncPollWait
	nowFn := nowFunc
	go func() {
		backoff := proactiveMinWait
		var timer *time.Timer
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		if initDelay > 0 {
			timer = time.NewTimer(initDelay)
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
		}
		for {
			if ctx.Err() != nil {
				return
			}
			// Wait for NTP clock sync on embedded speakers booting with a 1970 RTC
			// so we never cache an expired token as "+56 years valid" or sleep 5m.
			if nowFn().Year() < 2024 {
				if timer == nil {
					timer = time.NewTimer(pollWait)
				} else {
					timer.Reset(pollWait)
				}
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
				continue
			}
			stepCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, expiresAt, err := s.refreshLockedWithExpiry(stepCtx, nil, proactiveRefreshLead, "", false, false)
			cancel()

			var wait time.Duration
			wait, backoff = nextRefresherWaitWithNow(err, expiresAt, backoff, nowFn)

			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				timer.Reset(wait)
			}
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
		}
	}()
}

// WarmToken triggers a non-blocking background token load/refresh when the
// cached credential is missing, expired, or within 10 minutes of expiry.
// Calling it on wake/connect hides OAuth round-trips behind user speech.
func (s *Store) WarmToken(ctx context.Context) {
	if s == nil {
		return
	}
	path, err := s.filename()
	if err != nil || path == "" {
		return
	}
	if _, ok, triggerRefresh := s.tryCachedToken(nil); ok && !triggerRefresh {
		return
	} else if !ok {
		storeCacheMu.Lock()
		e := tokenCacheFor(path)
		if e.bgRefreshing {
			storeCacheMu.Unlock()
			return
		}
		e.bgRefreshing = true
		storeCacheMu.Unlock()
	}
	go func() {
		defer func() {
			storeCacheMu.Lock()
			if e := storeCaches[path]; e != nil {
				e.bgRefreshing = false
			}
			storeCacheMu.Unlock()
		}()
		parent := ctx
		if parent == nil {
			parent = context.Background()
		}
		bgCtx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		_, _ = s.refreshLocked(bgCtx, nil, 10*time.Minute, "", false, false)
	}()
}

// TokenForAccount also checks that credentials still belong to the requested
// account before using or refreshing them. A nil account accepts the current one.
func (s *Store) TokenForAccount(ctx context.Context, account *Status) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if tok, ok, triggerRefresh := s.tryCachedToken(account); ok {
		if triggerRefresh {
			path, _ := s.filename()
			var accountCopy *Status
			if account != nil {
				cp := *account
				accountCopy = &cp
			}
			go func() {
				defer func() {
					storeCacheMu.Lock()
					if e := storeCaches[path]; e != nil {
						e.bgRefreshing = false
					}
					storeCacheMu.Unlock()
				}()
				bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_, _ = s.refreshLocked(bgCtx, accountCopy, 10*time.Minute, "", false, false)
			}()
		}
		return tok, nil
	}
	return s.refreshLocked(ctx, account, time.Minute, "", false, false)
}

func (s *Store) refreshLocked(ctx context.Context, account *Status, threshold time.Duration, rejectedToken string, force, strictRejected bool) (string, error) {
	tok, _, err := s.refreshLockedWithExpiry(ctx, account, threshold, rejectedToken, force, strictRejected)
	return tok, err
}

func (s *Store) refreshLockedWithExpiry(ctx context.Context, account *Status, threshold time.Duration, rejectedToken string, force, strictRejected bool) (string, time.Time, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	defer unlock()
	c, err := s.load()
	if errors.Is(err, os.ErrNotExist) || (err == nil && !c.signedIn()) {
		s.invalidateCache()
		return "", time.Time{}, errors.New("ChatGPT is not signed in; run -chatgpt-auth login")
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if account != nil && (account.Subject != c.Subject || account.ClientID != c.ClientID) {
		return "", time.Time{}, errors.New("ChatGPT account changed")
	}
	path, _ := s.filename()
	if strictRejected && rejectedToken != "" {
		if c.AccessToken != rejectedToken {
			if time.Until(c.ExpiresAt) > cachedTokenMinRemain {
				s.updateCache(path, c)
				return c.AccessToken, c.ExpiresAt, nil
			}
			s.invalidateCache()
		} else {
			s.invalidateCache()
		}
	} else if !force && time.Until(c.ExpiresAt) > threshold {
		s.updateCache(path, c)
		return c.AccessToken, c.ExpiresAt, nil
	} else if force && rejectedToken != "" && c.AccessToken != rejectedToken && time.Until(c.ExpiresAt) > threshold {
		s.updateCache(path, c)
		return c.AccessToken, c.ExpiresAt, nil
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID}, "refresh_token": {c.RefreshToken}, "resource": {resource}}
	token, err := s.exchange(ctx, form)
	if err != nil {
		if oauth, ok := errors.AsType[*oauthError](err); ok && oauth.terminalRefresh() {
			c.clearTokens()
			if saveErr := s.save(c); saveErr != nil {
				return "", time.Time{}, saveErr
			}
			return "", time.Time{}, errors.New("ChatGPT session expired or was revoked; run -chatgpt-auth login")
		}
		return "", time.Time{}, err
	}
	if token.Scope == "" {
		token.Scope = c.Scope
	}
	c.AccessToken, c.RefreshToken, c.Scope = token.AccessToken, token.RefreshToken, token.Scope
	c.ExpiresAt = time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second)
	// A refreshed ID token is not used as identity until validated during sign-in.
	if err := s.saveFile(c); err != nil {
		return "", time.Time{}, err
	}
	if c.signedIn() {
		s.updateCache(path, c)
	} else {
		s.invalidateCache()
	}
	if !hasPlanScope(token.Scope) {
		return "", time.Time{}, errors.New("ChatGPT plan permission is missing; run -chatgpt-auth login")
	}
	return c.AccessToken, c.ExpiresAt, nil
}

func (s *Store) httpClient() *http.Client {
	var client http.Client
	if s.HTTP != nil {
		client = *s.HTTP
	}
	if client.Timeout == 0 {
		client.Timeout = 30 * time.Second
	}
	// Token-bearing POSTs must never be redirected to another origin.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

type oauthError struct {
	code   string
	status int
}

func (e *oauthError) Error() string {
	if e.code == "invalid_client" {
		return "ChatGPT client registration was rejected"
	}
	return fmt.Sprintf("ChatGPT authorization returned HTTP %d", e.status)
}

func (e *oauthError) terminalRefresh() bool {
	switch e.code {
	case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
		return true
	}
	return false
}

func authorizationTransportError(err error) error {
	const prefix = "ChatGPT authorization transport failed"
	// Transport errors can contain request URLs or proxy credentials. Expose
	// only fixed categories, never the error text or its associated fields.
	_, certificate := errors.AsType[*tls.CertificateVerificationError](err)
	_, dns := errors.AsType[*net.DNSError](err)
	network, isNetwork := errors.AsType[net.Error](err)
	var reason string
	switch {
	case certificate:
		reason = "TLS certificate verification failed"
	case dns:
		reason = "DNS lookup failed"
	case errors.Is(err, context.DeadlineExceeded) || isNetwork && network.Timeout():
		reason = "request timed out"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed), errors.Is(err, syscall.EPIPE):
		reason = "connection closed"
	case errors.Is(err, syscall.ECONNREFUSED):
		reason = "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		reason = "connection reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		reason = "network unreachable"
	default:
		return errors.New(prefix)
	}
	return errors.New(prefix + ": " + reason)
}

func isTransientExchangeErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	if _, ok := errors.AsType[http2.GoAwayError](err); ok {
		return true
	}
	if _, ok := errors.AsType[http2.StreamError](err); ok {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "http2: client conn is closed") ||
		strings.Contains(msg, "http2: client conn not usable") ||
		strings.Contains(msg, "http2: client connection lost") ||
		strings.Contains(msg, "http2: client connection force closed") ||
		strings.Contains(msg, "http2: server sent GOAWAY") ||
		strings.Contains(msg, "http2: server closed idle connection") ||
		strings.Contains(msg, "timeout awaiting response headers") ||
		strings.Contains(msg, "connection reset by peer")
}

func (s *Store) exchange(ctx context.Context, form url.Values) (tokenResponse, error) {
	endpoint := s.tokenURL
	if endpoint == "" {
		endpoint = issuer + "/api/accounts/oauth/token"
	}
	encoded := form.Encode()
	hc := s.httpClient()
	var resp *http.Response
	for attempt := range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if err != nil {
			return tokenResponse{}, errors.New("invalid ChatGPT authorization endpoint")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err = hc.Do(req)
		if err == nil {
			break
		}
		if attempt == 0 && ctx.Err() == nil && isTransientExchangeErr(err) {
			continue
		}
		if ctx.Err() != nil {
			return tokenResponse{}, fmt.Errorf("ChatGPT authorization: %w", ctx.Err())
		}
		return tokenResponse{}, authorizationTransportError(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCredentialBytes+1))
	if err != nil || len(body) > maxCredentialBytes {
		return tokenResponse{}, errors.New("cannot read ChatGPT authorization response")
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &failure)
		return tokenResponse{}, &oauthError{code: failure.Error, status: resp.StatusCode}
	}
	var token tokenResponse
	if json.Unmarshal(body, &token) != nil || token.AccessToken == "" || token.RefreshToken == "" || !strings.EqualFold(token.TokenType, "Bearer") || token.ExpiresIn <= 0 || token.ExpiresIn > 30*24*60*60 || strings.ContainsAny(token.AccessToken+token.RefreshToken, "\r\n") {
		return tokenResponse{}, errors.New("invalid ChatGPT authorization response")
	}
	return token, nil
}

// Logout revokes the renewable session, clears local tokens, and keeps the
// account registration and host identity for a later sign-in. A revocation
// failure is reported even though local sign-out still completes.
func (s *Store) Logout(ctx context.Context) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	c, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var revokeErr error
	if c.RefreshToken != "" {
		endpoint := s.revokeURL
		if endpoint == "" {
			endpoint = issuer + "/api/accounts/oauth/revoke"
		}
		form := url.Values{"token": {c.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {c.ClientID}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			revokeErr = errors.New("ChatGPT signed out locally; remote revocation was not confirmed; disconnect Bridge in ChatGPT settings")
		} else {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, err := s.httpClient().Do(req)
			if err != nil {
				revokeErr = errors.New("ChatGPT signed out locally; remote revocation was not confirmed; disconnect Bridge in ChatGPT settings")
			} else {
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					revokeErr = errors.New("ChatGPT signed out locally; remote revocation was not confirmed; disconnect Bridge in ChatGPT settings")
				}
			}
		}
	}
	c.clearTokens()
	if err := s.save(c); err != nil {
		return err
	}
	return revokeErr
}
