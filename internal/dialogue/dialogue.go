// Package dialogue keeps bounded, short-lived conversational context in RAM.
package dialogue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/llm"
)

// ActionMode controls what a routed action contributes to the next conversation.
type ActionMode string

const (
	Preserve ActionMode = "preserve"
	Append   ActionMode = "append"
	Reset    ActionMode = "reset"
)

func (m ActionMode) Valid() bool {
	return m == Preserve || m == Append || m == Reset
}

type Config struct {
	Enabled    bool `json:"enabled"`
	TTLSeconds int  `json:"ttl_seconds"`
	MaxTurns   int  `json:"max_turns"`
	MaxChars   int  `json:"max_chars"`
}

func DefaultConfig() Config {
	return Config{Enabled: true, TTLSeconds: 300, MaxTurns: 6, MaxChars: 12000}
}
func (c Config) Validate() error {
	if c.TTLSeconds < 30 || c.TTLSeconds > 86400 || c.MaxTurns < 1 || c.MaxTurns > 100 || c.MaxChars < 512 || c.MaxChars > 65536 {
		return errors.New("invalid dialogue_context limits")
	}
	return nil
}

type speakerKey struct{}

type cachedSpeakerHash struct {
	id   string
	hash string
}

var lastSpeakerHash atomic.Pointer[cachedSpeakerHash]

// WithSpeaker scopes context without retaining the raw device identifier.
func WithSpeaker(ctx context.Context, id string) context.Context {
	if c := lastSpeakerHash.Load(); c != nil && c.id == id {
		return context.WithValue(ctx, speakerKey{}, c.hash)
	}
	sum := sha256.Sum256([]byte(id))
	h := hex.EncodeToString(sum[:])
	lastSpeakerHash.Store(&cachedSpeakerHash{id: id, hash: h})
	return context.WithValue(ctx, speakerKey{}, h)
}
func key(ctx context.Context) string { s, _ := ctx.Value(speakerKey{}).(string); return s }

// SpeakerKey returns the anonymous key shared by this speaker's requests.
func SpeakerKey(ctx context.Context) string { return key(ctx) }

type turn struct {
	user, answer      string
	chars             int
	route             string
	private           bool
	at                time.Time
	homeQuestionUntil time.Time
}
type entry struct {
	turns         []turn
	replay        []turn
	replayReady   bool
	replayPartial string
	replayInvalid bool
	retryAnswered bool
	at            time.Time
	generation    uint64
	pending       bool
}
type Snapshot struct {
	Messages       []llm.Message
	PrivateHistory bool
	Route          string
	LastTurnAt     time.Time
}
type Ticket struct {
	key        string
	generation uint64
	replay     *replayState
}
type requestKey struct{}
type requestState struct {
	store  *Store
	ticket Ticket
}
type RestoredTurn struct {
	User, Answer string
	At           time.Time
}

type Store struct {
	cfg          Config
	mu           sync.Mutex
	entries      map[string]*entry
	defaultTurns []turn
	defaultAt    time.Time
	generation   uint64
	now          func() time.Time
}

func New(cfg Config) *Store { return &Store{cfg: cfg, entries: map[string]*entry{}, now: time.Now} }
func (s *Store) expired(e *entry) bool {
	return s.now().Sub(e.at) >= time.Duration(s.cfg.TTLSeconds)*time.Second
}
func snapshot(e *entry) Snapshot {
	var v Snapshot
	if e != nil && len(e.turns) > 0 {
		v.Messages = make([]llm.Message, 0, len(e.turns)*2)
		for _, t := range e.turns {
			v.Messages = append(v.Messages, llm.Message{Role: "user", Content: t.user}, llm.Message{Role: "assistant", Content: t.answer})
			v.PrivateHistory = v.PrivateHistory || t.private
			v.Route = t.route
			if !t.at.IsZero() {
				v.LastTurnAt = t.at
			}
		}
	}
	if len(v.Messages) > 0 && v.Route == "" {
		v.Route = "llm"
	}
	return v
}
func (s *Store) allocEntry(k string) *entry {
	if len(s.entries) >= 128 {
		var oldest string
		var at time.Time
		for ek, ee := range s.entries {
			if at.IsZero() || ee.at.Before(at) {
				oldest, at = ek, ee.at
			}
		}
		delete(s.entries, oldest)
	}
	e := new(entry)
	s.entries[k] = e
	return e
}
func (s *Store) claimDefaultLocked(k string) *entry {
	if len(s.defaultTurns) == 0 {
		return nil
	}
	turns, at := s.defaultTurns, s.defaultAt
	s.defaultTurns = nil
	s.defaultAt = time.Time{}
	if s.now().Sub(at) >= time.Duration(s.cfg.TTLSeconds)*time.Second {
		return nil
	}
	e := s.allocEntry(k)
	e.turns = turns
	e.at = at
	return e
}
func turnChars(t turn) int {
	if t.chars > 0 || (t.user == "" && t.answer == "") {
		return t.chars
	}
	return utf8.RuneCountInString(t.user) + utf8.RuneCountInString(t.answer)
}
func (s *Store) trimTurns(turns []turn) []turn {
	chars := 0
	for _, t := range turns {
		chars += turnChars(t)
	}
	exceededTurns := len(turns) > s.cfg.MaxTurns
	exceededChars := chars > s.cfg.MaxChars
	if !exceededTurns && !exceededChars {
		return turns
	}
	first := 0
	for first < len(turns) && (len(turns)-first > s.cfg.MaxTurns || chars > s.cfg.MaxChars) {
		chars -= turnChars(turns[first])
		first++
	}
	if first >= len(turns) {
		return nil
	}
	// Evict in blocks (hysteresis) for windows larger than 4 turns so the
	// oldest retained history prefix stays byte-identical across consecutive
	// turns and preserves upstream KV prompt-cache hits.
	if s.cfg.MaxTurns > 4 {
		block := min(6, s.cfg.MaxTurns/2)
		targetTurns := s.cfg.MaxTurns - block
		targetChars := s.cfg.MaxChars * 3 / 4
		for len(turns)-first > 1 && ((exceededTurns && len(turns)-first > targetTurns) || (exceededChars && chars > targetChars)) {
			chars -= turnChars(turns[first])
			first++
		}
	}
	if first > 0 {
		n := copy(turns, turns[first:])
		clear(turns[n:])
		return turns[:n]
	}
	return turns
}
func (s *Store) normalizeRestored(turns []RestoredTurn) ([]turn, time.Time) {
	if s == nil || !s.cfg.Enabled || len(turns) == 0 {
		return nil, time.Time{}
	}
	now := s.now()
	out := make([]turn, 0, len(turns))
	for _, t := range turns {
		if IsReset(t.User) {
			out = nil
			continue
		}
		if strings.TrimSpace(t.User) == "" || strings.TrimSpace(t.Answer) == "" {
			continue
		}
		at := t.At
		if at.IsZero() {
			at = now
		}
		out = append(out, turn{
			user:   t.User,
			answer: t.Answer,
			chars:  utf8.RuneCountInString(t.User) + utf8.RuneCountInString(t.Answer),
			route:  "llm",
			at:     at,
		})
	}
	if len(out) == 0 {
		return nil, time.Time{}
	}
	lastAt := out[len(out)-1].at
	if now.Sub(lastAt) >= time.Duration(s.cfg.TTLSeconds)*time.Second {
		return nil, time.Time{}
	}
	out = s.trimTurns(out)
	if len(out) == 0 {
		return nil, time.Time{}
	}
	return out, lastAt
}

// Hydrate populates a speaker's history from restored turns without overwriting live turns.
func (s *Store) Hydrate(speakerKey string, turns []RestoredTurn) int {
	if s == nil || !s.cfg.Enabled || speakerKey == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	restored, lastAt := s.normalizeRestored(turns)
	if len(restored) == 0 {
		return 0
	}
	e := s.entries[speakerKey]
	if e != nil {
		if (!s.expired(e) && len(e.turns) > 0) || e.pending {
			return 0
		}
		e.replay = nil
		e.replayReady = false
	} else {
		e = s.allocEntry(speakerKey)
	}
	e.turns = restored
	e.at = lastAt
	return len(restored)
}

// HydrateDefault stores fallback turns claimed once by the first speaker without live history.
func (s *Store) HydrateDefault(turns []RestoredTurn) int {
	if s == nil || !s.cfg.Enabled {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	restored, lastAt := s.normalizeRestored(turns)
	s.defaultTurns = restored
	s.defaultAt = lastAt
	return len(restored)
}

func (s *Store) View(ctx context.Context) Snapshot {
	if s == nil || !s.cfg.Enabled {
		return Snapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(ctx)
	e := s.entries[k]
	if e != nil && s.expired(e) {
		e.turns = nil
		e.replay = nil
		e.replayReady = false
		if !e.pending {
			delete(s.entries, k)
			e = nil
		}
	}
	if e == nil && len(s.defaultTurns) > 0 {
		e = s.claimDefaultLocked(k)
	}
	return snapshot(e)
}
func (s *Store) Begin(ctx context.Context) (Snapshot, Ticket) {
	if s == nil || !s.cfg.Enabled {
		return Snapshot{}, Ticket{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	ttl := time.Duration(s.cfg.TTLSeconds) * time.Second
	for k, e := range s.entries {
		if now.Sub(e.at) >= ttl {
			e.turns = nil
			e.replay = nil
			e.replayReady = false
			if !e.pending {
				delete(s.entries, k)
			}
		}
	}
	k := key(ctx)
	e := s.entries[k]
	if e == nil {
		if e = s.claimDefaultLocked(k); e == nil {
			e = s.allocEntry(k)
		}
	}
	if now.Sub(e.at) >= ttl {
		e.turns = nil
		e.replay = nil
		e.replayReady = false
	}
	var replay *replayState
	if e.replayReady && len(e.replay) > 0 {
		replay = &replayState{turns: slices.Clone(e.replay), at: e.at}
	}
	e.replayReady = false
	e.replayPartial = ""
	e.replayInvalid = false
	e.retryAnswered = false
	e.pending = true
	s.generation++
	e.generation = s.generation
	e.at = now
	return snapshot(e), Ticket{key: k, generation: e.generation, replay: replay}
}
func (s *Store) Commit(ctx context.Context, ticket Ticket, user, answer string, private bool) bool {
	return s.CommitRoute(ctx, ticket, "llm", user, answer, private)
}

// CommitRoute keeps the handler that owns the next elliptical reply with its history.
func (s *Store) CommitRoute(ctx context.Context, ticket Ticket, route, user, answer string, private bool) bool {
	if s == nil || !s.cfg.Enabled {
		return ctx.Err() == nil
	}
	if ticket.generation == 0 || key(ctx) != ticket.key || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ticket.key]
	if e == nil || e.generation != ticket.generation {
		return false
	}
	e.pending = false
	e.at = s.now()
	if strings.TrimSpace(answer) == "" {
		return true
	}
	chars := utf8.RuneCountInString(user) + utf8.RuneCountInString(answer)
	if chars > s.cfg.MaxChars {
		e.turns = nil
		return true
	}
	completed := turn{user: user, answer: answer, chars: chars, route: route, private: private, at: e.at}
	if route == "home" {
		reply := strings.TrimSpace(answer)
		if strings.HasSuffix(reply, "?") || strings.HasPrefix(strings.ToLower(reply), "уточните") {
			completed.homeQuestionUntil = e.at.Add(45 * time.Second)
		}
	}
	e.turns = s.trimTurns(append(e.turns, completed))
	return true
}

// RecordCloudTurn appends a completed spoken Yandex Q&A turn without stealing
// ownership from an active "llm" or "home" conversation. When the speaker has
// no active local topic (e.g. Yandex weather cleared prior LLM history), the
// turn is recorded under route "yandex" so elliptical cloud follow-ups remain
// on Yandex while an explicit transition to LLM still sees the cloud answer.
func (s *Store) RecordCloudTurn(ctx context.Context, ticket Ticket, user, answer string) bool {
	if s == nil || !s.cfg.Enabled {
		return ctx.Err() == nil
	}
	if ticket.generation == 0 || key(ctx) != ticket.key || ctx.Err() != nil {
		return false
	}
	user = strings.TrimSpace(user)
	answer = strings.TrimSpace(answer)
	if user == "" || answer == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ticket.key]
	if e == nil || e.generation != ticket.generation {
		return false
	}
	e.pending = false
	e.at = s.now()
	route := "yandex"
	if len(e.turns) > 0 {
		lastRoute := e.turns[len(e.turns)-1].route
		if lastRoute == "home" {
			return true
		}
		if lastRoute == "llm" {
			route = "llm"
		}
	}
	chars := utf8.RuneCountInString(user) + utf8.RuneCountInString(answer)
	if chars > s.cfg.MaxChars {
		return true
	}
	e.turns = s.trimTurns(append(e.turns, turn{user: user, answer: answer, chars: chars, route: route, at: e.at}))
	return true
}

// FinishAction commits only the current speaker's completed action. In particular,
// a failed command or a late reset must not erase a newer conversation.
func (s *Store) FinishAction(ctx context.Context, ticket Ticket, mode ActionMode, user, answer string) bool {
	if s == nil || !s.cfg.Enabled {
		return ctx.Err() == nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.current(ctx, ticket) {
		return false
	}
	e := s.entries[ticket.key]
	e.pending = false
	switch mode {
	case Reset:
		e.turns = nil
		e.replay = nil
		e.replayReady, e.replayInvalid, e.replayPartial = false, true, ""
	case Append:
		// Skip an oversized or silent reply without evicting the current topic.
		chars := utf8.RuneCountInString(user) + utf8.RuneCountInString(answer)
		if strings.TrimSpace(answer) == "" || chars > s.cfg.MaxChars {
			return true
		}
		// Home Assistant and the conversational model never share history.
		if len(e.turns) > 0 && e.turns[len(e.turns)-1].route == "home" {
			e.turns = nil
		}
		now := s.now()
		e.turns = s.trimTurns(append(e.turns, turn{route: "llm", user: user, answer: answer, chars: chars, at: now}))
		e.at = now
	}
	return true
}

// TakeHomeQuestion consumes the last clarification when this speaker supplies
// text. Preparing an audio stream (which may end in silence) does not consume it.
func (s *Store) TakeHomeQuestion(ctx context.Context, ticket Ticket) bool {
	return s.homeQuestion(ctx, ticket, true)
}

// HasHomeQuestion lets a tentative platform turn classify a follow-up
// without consuming the clarification if the device declines the turn.
func (s *Store) HasHomeQuestion(ctx context.Context, ticket Ticket) bool {
	return s.homeQuestion(ctx, ticket, false)
}

func (s *Store) homeQuestion(ctx context.Context, ticket Ticket, consume bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.current(ctx, ticket) {
		return false
	}
	turns := s.entries[ticket.key].turns
	if len(turns) == 0 {
		return false
	}
	last := &turns[len(turns)-1]
	open := s.now().Before(last.homeQuestionUntil)
	if consume {
		last.homeQuestionUntil = time.Time{}
	}
	return open
}

func (s *Store) Reset(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key(ctx))
}
func isNormTrimASCII(c byte) bool {
	switch c {
	case ' ', '.', ',', '!', '?', ':', ';', '"':
		return true
	}
	return false
}

func trimNormPunct(s string) string {
	for len(s) > 0 {
		if isNormTrimASCII(s[0]) {
			s = s[1:]
			continue
		}
		if len(s) >= 2 && s[0] == 0xc2 && (s[1] == 0xab || s[1] == 0xbb) { // « or »
			s = s[2:]
			continue
		}
		break
	}
	for len(s) > 0 {
		last := len(s) - 1
		if isNormTrimASCII(s[last]) {
			s = s[:last]
			continue
		}
		if len(s) >= 2 && s[last-1] == 0xc2 && (s[last] == 0xab || s[last] == 0xbb) { // « or »
			s = s[:last-1]
			continue
		}
		break
	}
	return s
}

func Normalize(text string) string {
	s := trimNormPunct(strings.TrimSpace(text))
	if s == "" {
		return ""
	}
	needsChange := false
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				needsChange = true
				break
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 'ё' || r == 'Ё' || unicode.IsUpper(r) || unicode.ToLower(r) != r {
			needsChange = true
			break
		}
		i += size
	}
	if !needsChange {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 'ё' || r == 'Ё' {
			b.WriteRune('е')
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

var followupPrefixes = [...]string{"а ", "и ", "еще ", "почему ", "зачем ", "повтори ", "расскажи подробнее", "объясни подробнее", "что из этого", "кто из них", "что ты имеешь в виду"}

func stripLeadingWakeNorm(norm string) string {
	for _, wake := range [...]string{"алиса", "яндекс"} {
		if rest, ok := strings.CutPrefix(norm, wake); ok && len(rest) > 0 && strings.ContainsAny(rest[:1], " ,.!?:;") {
			rest = Normalize(rest)
			if rest != "" {
				return rest
			}
		}
	}
	return norm
}

func IsReset(text string) bool {
	switch stripLeadingWakeNorm(Normalize(text)) {
	case "начни новый разговор", "начнем новый разговор", "забудь этот разговор", "сбрось контекст", "новый разговор", "новая тема", "сбрось диалог", "забудь все", "хватит об этом":
		return true
	}
	return false
}

// IsFollowup recognizes elliptical turns; explicit routing rules take priority.
func IsFollowup(text string) bool {
	text = stripLeadingWakeNorm(Normalize(text))
	switch text {
	case "да", "нет", "почему", "зачем", "повтори", "подробнее", "продолжай", "продолжи",
		"отвечай", "говори", "дальше", "рассказывай", "уточни", "поясни", "объясни",
		"вчера", "сегодня", "позавчера":
		return true
	}
	for _, p := range followupPrefixes {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// Start reserves ordering before classification and is idempotent for one request.
func (s *Store) Start(ctx context.Context) (context.Context, Snapshot, Ticket) {
	if request, ok := ctx.Value(requestKey{}).(requestState); ok && request.store == s {
		return ctx, s.View(ctx), request.ticket
	}
	view, ticket := s.Begin(ctx)
	return s.Use(ctx, ticket), view, ticket
}
func (s *Store) Use(ctx context.Context, ticket Ticket) context.Context {
	return context.WithValue(ctx, requestKey{}, requestState{s, ticket})
}
func (s *Store) current(ctx context.Context, ticket Ticket) bool {
	e := s.entries[ticket.key]
	return ctx.Err() == nil && key(ctx) == ticket.key && e != nil && e.generation == ticket.generation
}
func (s *Store) Current(ctx context.Context, ticket Ticket) bool {
	if ctx.Err() != nil {
		return false
	}
	if !s.cfg.Enabled {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current(ctx, ticket)
}

// Clear resets the topic only if this request is still the latest one.
func (s *Store) Clear(ctx context.Context, ticket Ticket) bool {
	if !s.cfg.Enabled {
		return ctx.Err() == nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.current(ctx, ticket) {
		return false
	}
	s.entries[ticket.key].turns = nil
	return true
}
