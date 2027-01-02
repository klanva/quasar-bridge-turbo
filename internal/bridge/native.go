package bridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	device "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/common/device_state"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	asrproto "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	asrcommon "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	cancellation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/cancel_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	continuation "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/continue_request"
	ack "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/input_start_ack"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_generate"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	"google.golang.org/protobuf/proto"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/fastpath"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/sound"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	platformaudio "github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

type Resolution struct {
	Route    string
	Answer   string
	speech   string // Optional TTS text with markup, separate from the displayed answer.
	private  bool
	fastPath bool
}
type Resolver interface {
	Resolve(context.Context, string) (Resolution, error)
}
type RoutedResolver interface {
	Decide(context.Context, string) RouteDecision
	ResolveDecision(context.Context, string, RouteDecision) (Resolution, error)
}
type FallbackResolver interface {
	Fallback(context.Context, string) (Resolution, error)
}
type speculativeResolver interface {
	PreviewRoute(context.Context, string) RouteDecision
	AllowsSpeculative() bool
}

type speculativeRun struct {
	text      string
	norm      string
	canonical string
	decision  RouteDecision
	ctx       context.Context
	cancel    context.CancelFunc
	aborted   atomic.Bool
	started   time.Time

	deliveryMu       sync.Mutex
	deltas           []string
	firstDelta       time.Time
	onDelta          func(string)
	preSplitter      *sentenceSplitter
	preStarted       bool
	preChunks        []string
	onPreChunk       func(string)
	preTextDone      bool
	webSearchStarted atomic.Bool
	onWebSearch      func()
	telemetryMu      sync.Mutex
	telemetry        llm.ResponseTelemetry

	// Pre-synthesized TTS state (guarded by Native.mu).
	preTTSID         string
	preTTSText       string
	preTTSStream     uint32
	preTTSSpeak      *server.TServerMessage
	preTTSBuf        [][]byte
	preTTSBytes      int
	preTTSClosed     bool
	preTTSUsed       bool
	preNextTTSID     string
	preNextTTSText   string
	preNextTTSStream uint32
	preNextTTSBuf    [][]byte
	preNextTTSBytes  int
	preNextTTSReady  bool
	preNextTTSClosed bool
	whisperChecked    bool
	whisper           bool
	whisperSnapPCMMS  int
	whisperSnapActive int
	whisperSnapFrames int

	result Resolution
	err    error
	done   chan struct{}
}

func (s *speculativeRun) markWebSearchStart() {
	if !s.webSearchStarted.CompareAndSwap(false, true) {
		return
	}
	s.deliveryMu.Lock()
	fn := s.onWebSearch
	s.deliveryMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *speculativeRun) attachWebSearch(fn func()) {
	if fn == nil {
		return
	}
	s.deliveryMu.Lock()
	s.onWebSearch = fn
	already := s.webSearchStarted.Load() && s.firstDelta.IsZero()
	s.deliveryMu.Unlock()
	if already {
		fn()
	}
}

func (s *speculativeRun) setTelemetry(rt llm.ResponseTelemetry) {
	s.telemetryMu.Lock()
	s.telemetry = rt
	s.telemetryMu.Unlock()
}

func (s *speculativeRun) getTelemetry() llm.ResponseTelemetry {
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	return s.telemetry
}

func (s *speculativeRun) abort() {
	s.aborted.Store(true)
	s.cancel()
}

func (s *speculativeRun) handleDeltaWithPreTTS(delta string, launchFirst func(string) bool, onQueued func()) {
	if delta == "" {
		return
	}
	s.deliveryMu.Lock()
	if s.firstDelta.IsZero() {
		s.firstDelta = time.Now()
	}
	if s.onDelta != nil {
		fn := s.onDelta
		s.deliveryMu.Unlock()
		fn(delta)
		return
	}
	if s.preSplitter == nil {
		s.deltas = append(s.deltas, delta)
		s.deliveryMu.Unlock()
		return
	}
	chunks := s.preSplitter.Feed(delta)
	var firstChunk string
	var restChunks []string
	var liveChunks []string
	queuedAdded := false
	onChunk := s.onPreChunk
	for _, c := range chunks {
		if onChunk != nil {
			liveChunks = append(liveChunks, c)
		} else if !s.preStarted {
			s.preStarted = true
			firstChunk = c
		} else if firstChunk != "" {
			restChunks = append(restChunks, c)
		} else {
			s.preChunks = append(s.preChunks, c)
			queuedAdded = true
		}
	}
	s.deliveryMu.Unlock()
	if firstChunk != "" {
		if launchFirst != nil && launchFirst(firstChunk) {
			if len(restChunks) > 0 {
				s.requeueOrDispatchPreChunks(restChunks)
				if onQueued != nil {
					onQueued()
				}
			}
		} else {
			all := make([]string, 0, 1+len(restChunks))
			all = append(all, firstChunk)
			all = append(all, restChunks...)
			s.requeueOrDispatchPreChunks(all)
		}
	} else if queuedAdded && onQueued != nil {
		onQueued()
	}
	for _, c := range liveChunks {
		onChunk(c)
	}
}

func (s *speculativeRun) handleTextDone(launchFirst func(string) bool, onQueued func()) {
	s.deliveryMu.Lock()
	if s.preTextDone {
		s.deliveryMu.Unlock()
		return
	}
	s.preTextDone = true
	if s.preSplitter == nil {
		s.deliveryMu.Unlock()
		return
	}
	rem, _, _ := s.preSplitter.Flush()
	if rem == "" {
		s.deliveryMu.Unlock()
		return
	}
	onChunk := s.onPreChunk
	var firstChunk string
	queuedAdded := false
	if onChunk == nil {
		if !s.preStarted {
			s.preStarted = true
			firstChunk = rem
		} else {
			s.preChunks = append(s.preChunks, rem)
			queuedAdded = true
		}
	}
	s.deliveryMu.Unlock()
	if onChunk != nil {
		onChunk(rem)
	} else if firstChunk != "" {
		if launchFirst == nil || !launchFirst(firstChunk) {
			s.requeueOrDispatchPreChunks([]string{firstChunk})
		}
	} else if queuedAdded && onQueued != nil {
		onQueued()
	}
}

func (s *speculativeRun) takePreChunks() []string {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	if s.onPreChunk != nil || len(s.preChunks) == 0 {
		return nil
	}
	chunks := s.preChunks
	s.preChunks = nil
	return chunks
}

func (s *speculativeRun) requeueOrDispatchPreChunks(chunks []string) {
	if len(chunks) == 0 {
		return
	}
	s.deliveryMu.Lock()
	fn := s.onPreChunk
	if fn == nil {
		s.preChunks = append(chunks, s.preChunks...)
		s.deliveryMu.Unlock()
		return
	}
	s.deliveryMu.Unlock()
	for _, c := range chunks {
		fn(c)
	}
}

// handleCompleteForPreTTS launches pre-TTS for an already-complete local or
// cached answer in one single Yandex TTS call (preserving natural prosody and
// avoiding unnecessary mid-phrase splitting).
func (s *speculativeRun) handleCompleteForPreTTS(text string, launchFirst func(string) bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	s.deliveryMu.Lock()
	if s.firstDelta.IsZero() {
		s.firstDelta = time.Now()
	}
	if s.preStarted || s.onPreChunk != nil {
		s.deliveryMu.Unlock()
		return
	}
	s.preStarted = true
	s.preTextDone = true
	s.deliveryMu.Unlock()
	if launchFirst == nil || !launchFirst(text) {
		s.requeueOrDispatchPreChunks([]string{text})
	}
}

func (s *speculativeRun) attachPreChunks(fn func(string)) []string {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.onPreChunk = fn
	queued := s.preChunks
	s.preChunks = nil
	return queued
}

func (s *speculativeRun) attachDelta(fn func(string)) {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.onDelta = fn
	for _, d := range s.deltas {
		fn(d)
	}
	s.deltas = nil
}

func (s *speculativeRun) firstDeltaTime() time.Time {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	return s.firstDelta
}

func (s *speculativeRun) hasPendingText() bool {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	if len(s.preChunks) > 0 {
		return true
	}
	return s.preSplitter != nil && s.preSplitter.hasBuffered()
}

type nativeRequest struct {
	speech                          *localSpeech
	private, afterSpeech            bool
	listening                       bool
	audioInput                      []byte
	audioInputBytes                 int
	inputTiming                     speechTiming
	whisperStream                   *whisperStream
	audioInputDone                  bool
	inputWhisper                    bool
	whisperDone                     chan struct{} // closed after publishing inputWhisper, nil when disabled
	musicPlaying                    bool
	request                         *request.TAliceRequestProto // populated only for local STT / offline sessions
	streaming                       bool
	listenOnStreamStart             bool
	partial                         atomic.Uint32
	responseID                      string
	final                           bool
	aggregateSeen                   bool
	aggregateFinalSeen              bool
	header                          *header.TEventHeader
	isText                          bool
	emptyVoice                      bool
	cloudRecorded                   bool
	ttsStarted                      bool
	gated                           bool
	input                           []byte
	id                              string
	tag                             string
	requestID                       string
	dialogID                        string
	sequenceNumber                  uint32
	text                            string
	route                           string
	ctx                             context.Context
	cancel                          context.CancelFunc
	started, canceled, local, cloud bool
	outputPending                   bool
	cloudFrames                     []cloudFrame
	cloudBytes                      int
	continuation                    []byte
	ttsID                           string
	ttsSpeakID                      string
	ttsRetriedID                    string
	progressTTS                     string
	stopProgress                    func()
	markedTTS                       bool // <speaker> can produce chained Opus streams.
	audio                           oggSpeech
	audioIsProgress                 bool
	audioStarted                    bool
	audioOpenedAt                   time.Time
	audioStream                     uint32
	audioWaiting                    bool
	audioWaitGen                    uint64
	progressAudioDone               chan struct{}
	progressAudioClosed             bool
	audioClosed                     bool
	streamReady                     chan struct{}
	firstTTSSent                    chan struct{}
	earlyStream                     bool
	earlyAudio                      bool
	spokenPrefix                    string
	firstSpeechAt                   time.Time
	streamStart                     time.Time
	firstDeltaSeen                  atomic.Bool
	ttsInFlight                     bool
	llmFinished                     bool
	ttsQueue                        []string
	nextTTSID                       string
	nextTTSText                     string
	nextTTSStream                   uint32
	nextTTSBuf                      [][]byte
	nextTTSBytes                    int
	nextTTSReady                    bool
	nextTTSClosed                   bool
	primerSpeak                     *server.TServerMessage
	cueFired                        bool
	cueCaptureID                    string
	cueCaptureText                  string
	cueCaptureSpeak                 *server.TServerMessage
	cueCaptureStream                uint32
	cueCapturePages                 [][]byte
	cueCaptureBytes                 int
	fastAudioCaptureID              string
	fastAudioCaptureText            string
	fastAudioCaptureStream          uint32
	fastAudioCaptureSpeak           *server.TServerMessage
	fastAudioCapturePages           [][]byte
	fastAudioCaptureBytes           int
	webSearchSeen                   atomic.Bool
	telemetryMu                     sync.Mutex
	telemetry                       llm.ResponseTelemetry
	specAttempts          int
	spec                  *speculativeRun
	specTimerCancel       context.CancelFunc
	specCancelGraceCancel context.CancelFunc
	specFlickerCand       string
	specFlickerNorm       string
	specFlickerCanon      string
	specCandidate         string
	specPartialN          int
	turnStarted                     time.Time
	firstTTSAt                      time.Time
	soundRequest                    *sound.Request
	soundDirective                  *soundDirective
	soundSealed                     bool
	expires                         *time.Timer
}

func (p *nativeRequest) reqTag() string {
	if p.tag != "" {
		return p.tag
	}
	return requestTag(p.id)
}

func (p *nativeRequest) setTelemetry(rt llm.ResponseTelemetry) {
	p.telemetryMu.Lock()
	p.telemetry = rt
	p.telemetryMu.Unlock()
}

func (p *nativeRequest) getTelemetry() llm.ResponseTelemetry {
	p.telemetryMu.Lock()
	defer p.telemetryMu.Unlock()
	return p.telemetry
}

// audioClockStart returns the wall-clock instant when the active Ogg output
// stream began (including any progress primer or web-search cue), falling back
// to firstTTSAt for legacy paths. Must be called under n.mu.
func (p *nativeRequest) audioClockStart() time.Time {
	if !p.audioOpenedAt.IsZero() {
		return p.audioOpenedAt
	}
	if !p.firstTTSAt.IsZero() {
		return p.firstTTSAt
	}
	return p.firstSpeechAt
}

type Native struct {
	voice                VoicePolicy
	voiceStreams         map[uint32]*localSpeech
	extensions           ExtensionHost
	connectionScope      string
	ctx                  context.Context
	cancel               context.CancelFunc
	up, down             Sender
	resolver             Resolver
	mu                   sync.Mutex
	listenTurn           *nativeRequest // Most recently accepted input on this speaker connection.
	stopListenAbort      func() bool    // Non-nil only after this turn actually sent ShouldListen.
	serverMu             sync.Mutex     // Orders inbound output and pending response replay.
	requests             map[string]*nativeRequest
	requestsByReqID      map[string]*nativeRequest
	micStreams           map[int64]*nativeRequest
	tts                  map[string]*nativeRequest
	streams              map[uint32]*nativeRequest
	blocked              map[uint32]*nativeRequest
	cloudStreams         map[uint32]*nativeRequest
	cloudBytes           int
	wg                   sync.WaitGroup
	webCues              *webCueCache
	opusPrimer           *opusPrimerCache
	fastAudio            *ttsAudioCache
	ttsWatchdogTimeout   time.Duration
	specFlickerGrace     time.Duration
	autoWhisperEnvSet    bool
	autoWhisperEnv       bool
	OnRoute              func(id, route string)
	onLocalText          func(id, text string)
	OnVoiceWake          func()
	WarmToken            func(context.Context)
	WarmConnection       func(context.Context)
	Tuning               *RuntimeTuning
	Metrics              *MetricsStore
	GateText             bool
	ShouldListen         bool
	StreamingTTS         bool
	SpeculativeASR       bool
	SpeculativeIdleDelay time.Duration
	SkipListenOnMusic    bool
	DecisionDelay        time.Duration
	SearchCues           bool
	EarlyCueDelay        time.Duration
	SlowCueDelay         time.Duration
	ProgressAfter        time.Duration
	ProgressInterval     time.Duration
}

func (n *Native) streamingTTSEnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.StreamingTTS.Load()
	}
	return n.StreamingTTS
}

func (n *Native) searchCuesEnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.SearchCues.Load()
	}
	return n.SearchCues
}

func (n *Native) skipListenOnMusicEnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.SkipListenOnMusic.Load()
	}
	return n.SkipListenOnMusic
}

func (n *Native) bareWakeListenLocked(p *nativeRequest) bool {
	return p != nil && !p.isText && (p.emptyVoice || fastpath.IsBareWake(p.text))
}

func (n *Native) bareWakeListen(p *nativeRequest) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.bareWakeListenLocked(p)
}

func (n *Native) speculativeASREnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.SpeculativeASR.Load()
	}
	return n.SpeculativeASR
}

func (n *Native) smartWebSearchEnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.SmartWebSearch.Load()
	}
	if e, ok := n.resolver.(*Engine); ok {
		return e.SmartWebSearch
	}
	return false
}

func (n *Native) autoWhisperEnabled() bool {
	if n.Tuning != nil {
		return n.Tuning.AutoWhisper.Load()
	}
	if n.autoWhisperEnvSet {
		return n.autoWhisperEnv
	}
	return os.Getenv("QUASAR_AUTO_WHISPER") == "1"
}

func (n *Native) activeModelName() string {
	if e, ok := n.resolver.(*Engine); ok && e.LLM != nil {
		if lc, ok := e.LLM.(*llm.Client); ok {
			if lc.SubscriptionModel != nil {
				if m := lc.SubscriptionModel(); m != "" {
					return m
				}
			}
			return lc.Model
		}
	}
	return ""
}

func (n *Native) stopSpecLocked(p *nativeRequest) {
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	if p.specCancelGraceCancel != nil {
		p.specCancelGraceCancel()
		p.specCancelGraceCancel = nil
	}
	if p.spec != nil {
		n.cleanupSpecPreTTSLocked(p.spec)
		p.spec.abort()
		p.spec = nil
	}
}

func (n *Native) cleanupSpecPreTTSLocked(s *speculativeRun) {
	if s == nil {
		return
	}
	if s.preNextTTSID != "" {
		nextID := s.preNextTTSID
		nextStream := s.preNextTTSStream
		nextClosed := s.preNextTTSClosed
		delete(n.tts, nextID)
		if nextStream != 0 {
			delete(n.streams, nextStream)
		}
		s.preNextTTSID = ""
		s.preNextTTSText = ""
		s.preNextTTSStream = 0
		s.preNextTTSBuf = nil
		s.preNextTTSBytes = 0
		s.preNextTTSReady = false
		s.preNextTTSClosed = false
		if !nextClosed {
			n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), nextID) })
		}
	}
	if s.preTTSID == "" || s.preTTSUsed {
		return
	}
	id := s.preTTSID
	streamID := s.preTTSStream
	closed := s.preTTSClosed
	delete(n.tts, id)
	if streamID != 0 {
		delete(n.streams, streamID)
	}
	s.preTTSID = ""
	s.preTTSText = ""
	s.preTTSStream = 0
	s.preTTSSpeak = nil
	s.preTTSBuf = nil
	s.preTTSBytes = 0
	s.preTTSClosed = false
	if !closed {
		n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
	}
}

func (n *Native) writeCtx() context.Context {
	if n.ctx != nil {
		return n.ctx
	}
	return context.Background()
}

// upForTurn checks per-turn cancellation before writing, then writes using the
// connection-scoped context so coder/websocket never closes the shared socket
// when a single turn or speculative run is canceled.
func (n *Native) upForTurn(turnCtx context.Context, k websocket.MessageType, b []byte) error {
	if turnCtx != nil {
		if err := turnCtx.Err(); err != nil {
			return err
		}
	}
	return n.up(n.writeCtx(), k, b)
}

func (n *Native) downForTurn(turnCtx context.Context, k websocket.MessageType, b []byte) error {
	if turnCtx != nil {
		if err := turnCtx.Err(); err != nil {
			return err
		}
	}
	return n.down(n.writeCtx(), k, b)
}

func NewNative(ctx context.Context, up, down Sender, resolver Resolver) *Native {
	ctx, cancel := context.WithCancel(ctx)
	ctx = sound.WithOutput(ctx, &sound.Output{Done: ctx.Done()})
	var extensions ExtensionHost
	if engine, ok := resolver.(*Engine); ok {
		extensions = engine.Extensions
	}
	return &Native{
		extensions:        extensions,
		connectionScope:   newID(),
		ctx:               ctx,
		cancel:            cancel,
		up:                up,
		down:              down,
		resolver:          resolver,
		ShouldListen:      true,
		opusPrimer:        &opusPrimerCache{},
		fastAudio:         newTTSAudioCache(maxFastAudioCacheEntries),
		autoWhisperEnvSet: true,
		autoWhisperEnv:    os.Getenv("QUASAR_AUTO_WHISPER") == "1",
		requests:          map[string]*nativeRequest{},
		requestsByReqID:   map[string]*nativeRequest{},
		micStreams:        map[int64]*nativeRequest{},
		tts:               map[string]*nativeRequest{},
		streams:           map[uint32]*nativeRequest{},
		blocked:           map[uint32]*nativeRequest{},
		cloudStreams:      map[uint32]*nativeRequest{},
	}
}
func (n *Native) Close() {
	n.cancel()
	n.mu.Lock()
	n.disarmListenLocked()
	n.listenTurn = nil
	for _, p := range n.requests {
		n.finishListening(p)
		p.canceled = true
		p.cancel()
		if p.expires != nil {
			p.expires.Stop()
		}
		n.stopSpecLocked(p)
		n.takeCloudLocked(p, false)
	}
	n.mu.Unlock()
	n.wg.Wait()
}
func (n *Native) Client(ctx context.Context, k websocket.MessageType, data []byte) error {
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if n.voice.privateInput() && k == websocket.MessageBinary {
		if known, cloud := n.inputBytes(data); known {
			if cloud {
				err := n.up(ctx, k, data)
				if err == nil && n.autoWhisperEnabled() {
					n.collectWhisperAudio(data)
				}
				return err
			}
			return nil
		}
	}
	if !n.voice.privateInput() && isRawBinaryStreamFrame(k, data) {
		err := n.up(ctx, k, data)
		if err == nil && n.autoWhisperEnabled() {
			n.collectWhisperAudio(data)
		}
		return err
	}
	if k == websocket.MessageBinary && n.autoWhisperEnabled() {
		n.collectWhisperAudio(data)
	}
	return n.ClientFrame(ctx, k, data, wire.Decode(data, wire.ClientToServer))
}

func (n *Native) ClientFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	return n.ClientFrameWithState(ctx, k, data, f, nil)
}

func (n *Native) ClientFrameWithState(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame, predecodedDS *device.TDeviceState) error {
	if err := n.ctx.Err(); err != nil {
		return err
	}
	if n.voice.privateInput() {
		if handled, err := n.voiceControl(ctx, f); handled {
			return err
		}
	}
	if f.Client == nil || f.Client.GetEvent() == nil {
		return n.up(ctx, k, data)
	}
	e := f.Client.GetEvent()
	if stat := e.GetRequestStat(); stat != nil {
		kind := "none"
		raw := strings.ToLower(stat.GetError())
		if raw != "" {
			kind = "other"
			if strings.Contains(raw, "timeout") || strings.Contains(raw, "timed out") || strings.Contains(raw, "deadline") {
				kind = "timeout"
			} else if strings.Contains(raw, "cancel") {
				kind = "canceled"
			}
		}
		timestamps := stat.GetTimestamps()
		reported := func(value string) bool { return value != "" && value != "0" }
		slog.Info("native_playback_status", "request", requestTag(stat.GetRequestMessageId()), "error_class", kind, "playback_reported", reported(timestamps.GetOnSoundPlayerBeginTime()) || reported(timestamps.GetOnPlayerBegin()), "finished_reported", reported(timestamps.GetOnSoundPlayerEndTime()) || reported(timestamps.GetOnPlayerEnd()))
	}
	var req *request.TAliceRequestProto
	switch f.Kind() {
	case "TextInput":
		req = e.GetTextInput()
	case "VoiceInput":
		req = e.GetVoiceInput()
		if req != nil && n.OnVoiceWake != nil {
			n.OnVoiceWake()
		}
	case "SpeechInput":
		req = e.GetSpeechInput()
	}
	if req != nil {
		if event, owned := decodeTrackEvent(req.GetRequest().GetEvent()); owned {
			return n.trackEvent(req, e.GetHeader().GetMessageId(), event)
		}
	}
	if req != nil && f.Kind() == "TextInput" && strings.TrimSpace(req.GetRequest().GetEvent().GetText()) == "" {
		return n.up(ctx, k, data)
	}
	if req != nil {
		id := e.GetHeader().GetMessageId()
		if id == "" {
			if n.voice.privateInput() {
				return nil
			}
			return n.up(ctx, k, data)
		}
		scope := "connection:" + n.connectionScope
		if id := req.GetApplication().GetDeviceId(); id != "" {
			scope = "device:" + id
		} else if id := req.GetApplication().GetUuid(); id != "" {
			scope = "uuid:" + id
		}
		pctx, cancel := context.WithTimeout(dialogue.WithSpeaker(n.ctx, scope), 90*time.Second)
		pctx = context.WithValue(pctx, commandOriginKey{}, commandOrigin{RequestID: cmp.Or(req.GetHeader().GetRequestId(), id), InputType: f.Kind(), logTag: requestTag(id)})
		if tag := req.GetEventSource().GetId(); e.GetVoiceInput() != nil && tag != "" {
			pctx = context.WithValue(pctx, wakewordTagKey{}, tag)
		}
		pctx = reply.WithPolicy(pctx)
		deviceState := predecodedDS
		if deviceState == nil {
			deviceState = decodeDeviceState(req)
		}
		playerState := nativePlaybackStateFrom(deviceState)
		pctx = sound.WithPlaybackState(pctx, playerState)
		moment := nativeTurnMomentFrom(deviceState, time.Now())
		pctx = withTurnMoment(pctx, moment)
		reqTag := requestTag(id)
		slog.Info("native_player_state", "request", reqTag, "present", playerState.Present, "player_state", playerState.PlayerState, "offset_known", playerState.OffsetKnown, "offset_ms", playerState.OffsetMS, "has_stream", playerState.StreamID != "", "stream_tag", requestTag(playerState.StreamID))
		reqHdr := req.GetHeader()
		isText := f.Kind() == "TextInput"
		gated := !isText || n.GateText
		p := &nativeRequest{
			id:             id,
			tag:            reqTag,
			requestID:      reqHdr.GetRequestId(),
			dialogID:       reqHdr.GetDialogId(),
			sequenceNumber: reqHdr.GetSequenceNumber(),
			text:           req.GetRequest().GetEvent().GetText(),
			ctx:            pctx,
			cancel:         cancel,
			outputPending:  true,
			musicPlaying:   moment.MusicPlaying,
			header:         proto.Clone(e.GetHeader()).(*header.TEventHeader),
			isText:         isText,
			gated:          gated,
		}
		p.ctx = sound.WithPlayer(p.ctx, func(ctx context.Context, request sound.Request) error {
			return n.queueSound(ctx, p, request)
		})
		if !gated {
			p.input = append([]byte{}, data...)
		}

		slog.Info("native_request_shape", "request", reqTag, "has_spotter", req.GetSpotterPhrase() != "", "text_bytes", len(p.text), "event_type", req.GetRequest().GetEvent().GetType().String(), "stream", e.GetHeader().GetStreamId(), "unknown_request_bytes", len(req.ProtoReflect().GetUnknown()), "payload_bytes", len(req.GetRequest().GetEvent().GetPayloadRaw()))
		n.mu.Lock()
		if n.requests[id] != nil {
			n.mu.Unlock()
			cancel()
			return nil
		}
		if len(n.requests) >= 128 {
			n.mu.Unlock()
			cancel()
			return errors.New("too many pending native requests")
		}
		if preparer, ok := n.resolver.(interface {
			Prepare(context.Context) context.Context
		}); ok {
			p.ctx = preparer.Prepare(p.ctx)
		}
		p.expires = time.AfterFunc(90*time.Second, func() {
			n.serverMu.Lock()
			defer n.serverMu.Unlock()
			n.mu.Lock()
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			n.stopSpecLocked(p)
			var abortBytes []byte
			if n.listenTurn == p {
				abortBytes = n.prepareAbortListenLocked(p)
				n.listenTurn = nil
			}
			if len(p.cloudFrames) > 0 || n.hasCloudStreamLocked(p) {
				// Expiry cannot release an orphaned TTS stream to the speaker.
				// Fail this connection closed instead of keeping unbounded tombstones.
				n.cancel()
			}
			n.takeCloudLocked(p, false)
			delete(n.requests, p.id)
			if p.requestID != "" && n.requestsByReqID[p.requestID] == p {
				delete(n.requestsByReqID, p.requestID)
			}
			if p.header != nil && p.header.StreamId != nil && n.micStreams[p.header.GetStreamId()] == p {
				delete(n.micStreams, p.header.GetStreamId())
			}
			for id, q := range n.tts {
				if q == p {
					delete(n.tts, id)
				}
			}
			for stream, q := range n.blocked {
				if q == p {
					delete(n.blocked, stream)
				}
			}
			for stream, q := range n.streams {
				if q == p {
					delete(n.streams, stream)
				}
			}
			n.mu.Unlock()
			n.sendAbortListen(p, abortBytes)
		})
		var speechCtx context.Context
		if !p.isText && n.voice.privateInput() {
			rule := n.voice.selectInput(req.GetEventSource().GetId(), req.GetSpotterPhrase())
			key := uint32(p.header.GetStreamId())
			if n.voiceStreams == nil {
				n.voiceStreams = map[uint32]*localSpeech{}
			}
			if old := n.voiceStreams[key]; old != nil {
				old.cancel()
				old.end()
			}
			if len(n.voiceStreams) >= 128 {
				n.mu.Unlock()
				cancel()
				return errors.New("too many voice streams")
			}
			if rule.Mode != VoiceCloud {
				s := &localSpeech{rule: rule, waitUntil: time.Now().Add(750 * time.Millisecond), pcm: make(chan []byte, 96)}
				speechCtx, s.cancel = context.WithTimeout(p.ctx, 35*time.Second)
				p.gated, p.audioInputDone, p.speech, p.input, p.text = false, true, s, nil, ""
				p.request = proto.Clone(req).(*request.TAliceRequestProto)
			}
			n.voiceStreams[key] = p.speech
		}
		n.requests[id] = p
		if p.requestID != "" {
			n.requestsByReqID[p.requestID] = p
		}
		if !isText && p.header != nil && p.header.StreamId != nil {
			n.micStreams[p.header.GetStreamId()] = p
		}
		n.disarmListenLocked()
		var prevTTSID, prevNextTTSID string
		var prevNextTTSClosed bool
		if !isText {
			if prev := n.listenTurn; prev != nil && prev != p && !prev.canceled && !prev.audioClosed &&
				(prev.local || prev.earlyStream || prev.ttsInFlight || prev.ttsID != "" || prev.nextTTSID != "" || prev.spec != nil) {
				n.finishListening(prev)
				prev.canceled = true
				prev.cancel()
				n.stopSpecLocked(prev)
				n.takeCloudLocked(prev, true)
				if prev.speech == nil || prev.speech.rule.Mode != VoiceOffline {
					prevTTSID = prev.ttsID
					prevNextTTSID = prev.nextTTSID
					prevNextTTSClosed = prev.nextTTSClosed
				}
				if prev.nextTTSID != "" {
					if prev.nextTTSReady || prev.nextTTSClosed {
						delete(n.tts, prev.nextTTSID)
					}
					if prev.nextTTSStream != 0 {
						delete(n.streams, prev.nextTTSStream)
						n.blocked[prev.nextTTSStream] = prev
					}
					prev.nextTTSID = ""
					prev.nextTTSText = ""
					prev.nextTTSStream = 0
					prev.nextTTSBuf = nil
					prev.nextTTSBytes = 0
					prev.nextTTSReady = false
					prev.nextTTSClosed = false
				}
			}
		}
		n.listenTurn = p
		if n.WarmConnection != nil && !p.isText && !p.offline() && !n.voice.Offline() {
			n.WarmConnection(n.ctx)
		}
		if n.WarmToken != nil && !p.offline() && !n.voice.Offline() {
			n.WarmToken(n.ctx)
		}
		if !p.isText {
			p.listening = true
			n.notify(p, "listening.started")
		}
		n.mu.Unlock()
		if prevTTSID != "" {
			id := prevTTSID
			n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
		}
		if prevNextTTSID != "" && !prevNextTTSClosed && prevNextTTSID != prevTTSID {
			id := prevNextTTSID
			n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
		}
		if p.speech != nil {
			return n.startRecognition(p, speechCtx)
		}
		if p.gated {
			gated, err := wire.EnableApproval(f)
			if err != nil {
				return err
			}
			if err := n.up(ctx, k, gated); err != nil {
				return err
			}
		}
		// The original input stays local until routing has selected exactly one executor.
		n.maybeResolve(p)
		return nil
	}
	if c := e.GetContinueRequest(); c != nil {
		n.mu.Lock()
		p := n.requests[c.GetRequestMessageId()]
		if p != nil && (p.canceled || p.local || p.speech != nil) {
			n.mu.Unlock()
			return nil
		}
		if p != nil && !p.cloud {
			if p.continuation != nil {
				n.mu.Unlock()
				return nil
			}
			p.continuation = append([]byte{}, data...)
			n.mu.Unlock()
			n.maybeResolve(p)
			return nil
		}
		n.mu.Unlock()
	}
	if c := e.GetCancelRequest(); c != nil {
		n.mu.Lock()
		p := n.requests[c.GetRequestMessageId()]
		ttsID := ""
		nextTTSID := ""
		nextTTSClosed := false
		var abortBytes []byte
		if p != nil {
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			n.stopSpecLocked(p)
			abortBytes = n.prepareAbortListenLocked(p)
			n.takeCloudLocked(p, true)
			ttsID = p.ttsID
			nextTTSID = p.nextTTSID
			nextTTSClosed = p.nextTTSClosed
			if nextTTSID != "" {
				if p.nextTTSReady || p.nextTTSClosed {
					delete(n.tts, nextTTSID)
				}
				if p.nextTTSStream != 0 {
					delete(n.streams, p.nextTTSStream)
					n.blocked[p.nextTTSStream] = p
				}
				p.nextTTSID = ""
				p.nextTTSText = ""
				p.nextTTSStream = 0
				p.nextTTSBuf = nil
				p.nextTTSBytes = 0
				p.nextTTSReady = false
				p.nextTTSClosed = false
			}
		}
		n.mu.Unlock()
		if p != nil {
			n.sendAbortListen(p, abortBytes)
		}
		if p != nil && p.speech != nil {
			if ttsID != "" && p.speech.rule.Mode != VoiceOffline {
				id := ttsID
				n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
			}
			return nil
		}
		err := n.up(ctx, k, data)
		if ttsID != "" {
			id := ttsID
			n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
		}
		if nextTTSID != "" && !nextTTSClosed && nextTTSID != ttsID {
			id := nextTTSID
			n.wg.Go(func() { _ = n.sendCancel(n.writeCtx(), id) })
		}
		return err
	}
	return n.up(ctx, k, data)
}
func (n *Native) findLocked(h *header.TEventHeader) (*nativeRequest, bool) {
	if h == nil {
		return nil, false
	}
	sub := h.GetSubRequestRef()
	ids := [3]string{h.GetRefMessageId(), sub.GetMessageId(), sub.GetRequestId()}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if p := n.tts[id]; p != nil {
			return p, true
		}
		if p := n.requests[id]; p != nil {
			return p, false
		}
		if p := n.requestsByReqID[id]; p != nil {
			return p, false
		}
	}
	return nil, false
}
func decodeServerFrame(k websocket.MessageType, data []byte) wire.Frame {
	if isRawBinaryStreamFrame(k, data) {
		return wire.Frame{Raw: data}
	}
	return wire.Decode(data, wire.ServerToClient)
}

func (n *Native) Server(ctx context.Context, k websocket.MessageType, data []byte) error {
	return n.ServerFrame(ctx, k, data, decodeServerFrame(k, data))
}

func (n *Native) ServerFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	if err := n.ctx.Err(); err != nil {
		return err
	}
	held, p, isTTS, resolved, err := n.holdCloud(f, k, data)
	if held || err != nil {
		return err
	}
	return n.serverFrameResolved(ctx, k, data, f, p, isTTS, resolved)
}

func (n *Native) server(ctx context.Context, k websocket.MessageType, data []byte) error {
	return n.serverFrame(ctx, k, data, decodeServerFrame(k, data))
}

func (n *Native) serverFrame(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame) error {
	return n.serverFrameResolved(ctx, k, data, f, nil, false, false)
}

func (n *Native) serverFrameResolved(ctx context.Context, k websocket.MessageType, data []byte, f wire.Frame, resolvedP *nativeRequest, resolvedTTS bool, hasResolved bool) error {
	if f.Server == nil {
		if len(data) >= 4 {
			streamID := binary.BigEndian.Uint32(data)
			n.mu.Lock()
			p := n.streams[streamID]
			drop := n.blocked[streamID] != nil || (p != nil && p.canceled)
			if p != nil && p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && streamID == p.spec.preTTSStream && !drop {
				const maxSpecPreTTSBytes = 256 * 1024
				payload := data[4:]
				if len(payload) > 0 && p.spec.preTTSBytes+len(payload) <= maxSpecPreTTSBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.spec.preTTSBuf = append(p.spec.preTTSBuf, cp)
					p.spec.preTTSBytes += len(cp)
				}
				n.mu.Unlock()
				return nil
			}
			if p != nil && p.spec != nil && p.spec.preNextTTSID != "" && streamID == p.spec.preNextTTSStream && !drop {
				const maxSpecPreNextTTSBytes = 256 * 1024
				payload := data[4:]
				if len(payload) > 0 && p.spec.preNextTTSBytes+len(payload) <= maxSpecPreNextTTSBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.spec.preNextTTSBuf = append(p.spec.preNextTTSBuf, cp)
					p.spec.preNextTTSBytes += len(cp)
				}
				n.mu.Unlock()
				return nil
			}
			if p != nil && p.earlyStream && p.nextTTSID != "" && streamID == p.nextTTSStream && !drop {
				const maxLookaheadBytes = 512 * 1024
				payload := data[4:]
				if len(payload) > 0 && p.nextTTSBytes+len(payload) <= maxLookaheadBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.nextTTSBuf = append(p.nextTTSBuf, cp)
					p.nextTTSBytes += len(cp)
				}
				n.mu.Unlock()
				return nil
			}
			if p != nil && !drop && p.fastAudioCaptureID != "" && p.ttsID == p.fastAudioCaptureID && streamID == p.fastAudioCaptureStream {
				payload := data[4:]
				if len(payload) > 0 && p.fastAudioCaptureBytes+len(payload) <= maxFastAudioEntryBytes {
					cp := make([]byte, len(payload))
					copy(cp, payload)
					p.fastAudioCapturePages = append(p.fastAudioCapturePages, cp)
					p.fastAudioCaptureBytes += len(cp)
				}
			}
			if p != nil && (p.streaming || p.markedTTS) && !drop {
				if p.cueCaptureID != "" && p.ttsID == p.cueCaptureID && streamID == p.cueCaptureStream {
					payload := data[4:]
					if len(payload) > 0 && p.cueCaptureBytes+len(payload) <= maxWebCueBytes {
						cp := make([]byte, len(payload))
						copy(cp, payload)
						p.cueCapturePages = append(p.cueCapturePages, cp)
						p.cueCaptureBytes += len(cp)
					}
				}
				audioStream := p.audioStream
				primerSpeak := p.primerSpeak
				n.mu.Unlock()
				// p.audio is owned by n.serverMu; perform Ogg CRC/repacking outside n.mu.
				before := p.audio.granule
				out, err := p.audio.feedWithPrefix(audioStream, data[4:])
				if err != nil {
					n.mu.Lock()
					p.cancel()
					abortBytes := n.prepareAbortListenLocked(p)
					n.mu.Unlock()
					n.sendAbortListen(p, abortBytes)
					return err
				}
				if primerSpeak != nil && len(p.audio.head) >= 19 && len(p.audio.tags) >= 8 {
					n.storeOpusPrimer(primerSpeak, p.audio.head, p.audio.tags)
					n.mu.Lock()
					p.primerSpeak = nil
					n.mu.Unlock()
				}
				if len(out) > 0 {
					if err := n.down(ctx, k, out); err != nil {
						n.mu.Lock()
						p.cancel()
						abortBytes := n.prepareAbortListenLocked(p)
						n.mu.Unlock()
						n.sendAbortListen(p, abortBytes)
						return err
					}
					if p.audio.granule > before {
						n.mu.Lock()
						p.noteFirstAudio()
						n.mu.Unlock()
					}
				}
				return nil
			}
			var primerSpeak *server.TServerMessage
			if p != nil && !drop && p.primerSpeak != nil {
				primerSpeak = p.primerSpeak
			}
			n.mu.Unlock()
			if primerSpeak != nil {
				if head, tags, ok := extractOggHeadAndTags(data[4:]); ok {
					n.storeOpusPrimer(primerSpeak, head, tags)
					n.mu.Lock()
					p.primerSpeak = nil
					n.mu.Unlock()
				}
			}
			if drop {
				return nil
			}
		}
		return n.down(ctx, k, data)
	}
	if sc := f.Server.GetStreamControl(); sc != nil {
		n.mu.Lock()
		if n.blocked[uint32(sc.GetStreamId())] != nil {
			if sc.GetClose() != nil {
				delete(n.blocked, uint32(sc.GetStreamId()))
			}
			n.mu.Unlock()
			return nil
		}
		p := n.tts[sc.GetMessageId()]
		if p == nil {
			p = n.streams[uint32(sc.GetStreamId())]
		}
		if sc.GetClose() != nil {
			delete(n.streams, uint32(sc.GetStreamId()))
		}
		if p != nil && p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && ((sc.GetMessageId() != "" && sc.GetMessageId() == p.spec.preTTSID) || (p.spec.preTTSStream != 0 && uint32(sc.GetStreamId()) == p.spec.preTTSStream)) {
			var launchNextSpec *speculativeRun
			var failedSpec *speculativeRun
			var failedText string
			if sc.GetClose() != nil {
				delete(n.tts, p.spec.preTTSID)
				if sc.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
					failedSpec = p.spec
					failedText = p.spec.preTTSText
					p.spec.preTTSID = ""
					p.spec.preTTSText = ""
					p.spec.preTTSStream = 0
					p.spec.preTTSSpeak = nil
					p.spec.preTTSBuf = nil
					p.spec.preTTSBytes = 0
					p.spec.preTTSClosed = false
				} else {
					p.spec.preTTSClosed = true
					if p.spec.decision.Route == "fastpath" && n.fastAudio != nil &&
						isStaticFastPathPhrase(p.spec.preTTSText) &&
						(!n.autoWhisperEnabled() || (p.spec.whisperChecked && !p.spec.whisper)) &&
						p.spec.preTTSSpeak != nil && len(p.spec.preTTSBuf) > 0 {
						n.fastAudio.put(p.spec.preTTSText, p.spec.preTTSSpeak, p.spec.preTTSBuf)
					}
					launchNextSpec = p.spec
				}
			}
			n.mu.Unlock()
			if failedSpec != nil && failedText != "" && !failedSpec.aborted.Load() {
				failedSpec.requeueOrDispatchPreChunks([]string{failedText})
			}
			if launchNextSpec != nil {
				n.maybeLaunchSpecPreTTSNext(p, launchNextSpec)
			}
			return nil
		}
		if p != nil && p.spec != nil && p.spec.preNextTTSID != "" && ((sc.GetMessageId() != "" && sc.GetMessageId() == p.spec.preNextTTSID) || (p.spec.preNextTTSStream != 0 && uint32(sc.GetStreamId()) == p.spec.preNextTTSStream)) {
			var failedSpec *speculativeRun
			var failedText string
			if sc.GetClose() != nil {
				delete(n.tts, p.spec.preNextTTSID)
				if sc.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
					failedSpec = p.spec
					failedText = p.spec.preNextTTSText
					p.spec.preNextTTSID = ""
					p.spec.preNextTTSText = ""
					p.spec.preNextTTSStream = 0
					p.spec.preNextTTSBuf = nil
					p.spec.preNextTTSBytes = 0
					p.spec.preNextTTSReady = false
					p.spec.preNextTTSClosed = false
				} else {
					p.spec.preNextTTSClosed = true
				}
			}
			n.mu.Unlock()
			if failedSpec != nil && failedText != "" && !failedSpec.aborted.Load() {
				failedSpec.requeueOrDispatchPreChunks([]string{failedText})
			}
			return nil
		}
		if p != nil && p.nextTTSID != "" && ((sc.GetMessageId() != "" && sc.GetMessageId() == p.nextTTSID) || (p.nextTTSStream != 0 && uint32(sc.GetStreamId()) == p.nextTTSStream)) {
			if sc.GetClose() != nil {
				delete(n.tts, p.nextTTSID)
				if sc.GetClose().GetReason() != stream.TStreamControl_TActionClose_OK {
					p.nextTTSBuf = nil
					p.nextTTSBytes = 0
					p.nextTTSID = ""
					p.nextTTSText = ""
					p.nextTTSStream = 0
					p.nextTTSReady = false
					p.nextTTSClosed = false
				} else {
					p.nextTTSClosed = true
				}
			}
			n.mu.Unlock()
			return nil
		}
		original := n.requests[sc.GetMessageId()]
		if p != nil {
			if p.canceled {
				n.mu.Unlock()
				return nil
			}
			var closeAbortBytes []byte
			if close := sc.GetClose(); close != nil && close.GetReason() != stream.TStreamControl_TActionClose_OK && p.streaming {
				closeAbortBytes = n.prepareAbortListenLocked(p)
				p.cancel()
			}
			if (p.streaming || p.markedTTS) && sc.GetClose() != nil {
				if err := p.audio.endSource(); err != nil {
					p.cancel()
					if len(closeAbortBytes) == 0 {
						closeAbortBytes = n.prepareAbortListenLocked(p)
					}
					n.mu.Unlock()
					n.sendAbortListen(p, closeAbortBytes)
					return err
				}
				wasProgress := false
				if p.audioIsProgress && sc.GetClose().GetReason() == 0 {
					n.closeProgressAudioDoneLocked(p)
					if !p.earlyStream {
						p.ttsInFlight = false
						audioStream := p.audioStream
						if !p.audioWaiting {
							p.audioWaiting = true
							n.waitAudio(p)
						}
						n.mu.Unlock()
						tail := p.audio.flushPending(0, 0)
						if len(tail) > 0 {
							if err := n.down(ctx, k, frameAudio(audioStream, tail)); err != nil {
								return err
							}
						}
						return nil
					}
					// Early streaming attached while "а" was in flight; hand off straight
					// to the pipelined nextTTSID / queued chunk without extra wait.
					p.audioIsProgress = false
					wasProgress = true
				}
				if p.earlyStream && sc.GetClose().GetReason() == 0 {
					if msgID := sc.GetMessageId(); msgID != "" && msgID != p.progressTTS {
						delete(n.tts, msgID)
					}
					if p.cueCaptureID != "" && (sc.GetMessageId() == p.cueCaptureID || p.ttsID == p.cueCaptureID) {
						n.finishCueCaptureLocked(p)
					}
					var spliced []byte
					if p.nextTTSID != "" {
						promotedID := p.nextTTSID
						promotedText := p.nextTTSText
						wasReady := p.nextTTSReady
						wasClosed := p.nextTTSClosed
						nextBuf := p.nextTTSBuf
						p.nextTTSID = ""
						p.nextTTSText = ""
						p.nextTTSStream = 0
						p.nextTTSBuf = nil
						p.nextTTSBytes = 0
						p.nextTTSReady = false
						p.nextTTSClosed = false
						n.mu.Unlock()

						tail := p.audio.flushPending(0, 0)
						spliced = append(spliced, tail...)
						p.audio.next()
						p.audio.source.discardAudio = false
						for _, raw := range nextBuf {
							out, feedErr := p.audio.feed(raw)
							if feedErr != nil {
								n.mu.Lock()
								p.cancel()
								abortBytes := n.prepareAbortListenLocked(p)
								n.mu.Unlock()
								n.sendAbortListen(p, abortBytes)
								return feedErr
							}
							spliced = append(spliced, out...)
						}
						if !wasClosed {
							// Lookahead sentence is still streaming live from Yandex; promote to active.
							n.mu.Lock()
							p.ttsID = promotedID
							if wasReady {
								p.ttsSpeakID = promotedID
							} else if !p.audioWaiting {
								// Chunk 1 finished before lookahead TtsSpeak arrived; keep Ogg stream alive.
								p.audioWaiting = true
								if wasProgress {
									n.waitAudio(p)
								} else {
									n.waitAudioAfter(p, keepaliveDelay(p.audio.duration(), p.audioClockStart(), 800*time.Millisecond))
								}
							}
							p.ttsInFlight = true
							audioStream := p.audioStream
							var launchNextID, launchNextText string
							whisper := p.inputWhisper
							if len(p.ttsQueue) > 0 {
								launchNextText = strings.Join(p.ttsQueue, " ")
								p.ttsQueue = nil
								launchNextID = newID()
								p.nextTTSID = launchNextID
								p.nextTTSText = launchNextText
								n.tts[launchNextID] = p
							}
							n.mu.Unlock()
							if !wasReady {
								n.armTTSWatchdog(p, promotedID, promotedText, whisper)
							}
							if len(spliced) > 0 {
								if err := n.down(ctx, k, frameAudio(audioStream, spliced)); err != nil {
									return err
								}
								n.mu.Lock()
								p.noteFirstAudio()
								n.mu.Unlock()
							}
							if launchNextID != "" {
								n.wg.Go(func() {
									if err := n.sendTtsGenerate(p.ctx, launchNextID, launchNextText, whisper); err != nil {
										p.clearNextTTS(n, launchNextID)
									}
								})
							}
							return nil
						}
						// Lookahead sentence already completed; finalize its Ogg segment and fall through.
						if err := p.audio.endSource(); err != nil {
							n.mu.Lock()
							p.cancel()
							abortBytes := n.prepareAbortListenLocked(p)
							n.mu.Unlock()
							n.sendAbortListen(p, abortBytes)
							return err
						}
						n.mu.Lock()
						p.noteFirstAudio()
					}
					if len(p.ttsQueue) > 0 || !p.llmFinished {
						audioStream := p.audioStream
						if len(p.ttsQueue) > 0 {
							// Coalesce all queued sentences into one Yandex TTS call to eliminate
							// serial round-trip gaps and preserve natural Russian intonation.
							nextText := strings.Join(p.ttsQueue, " ")
							p.ttsQueue = nil
							nextID := newID()
							p.ttsID = nextID
							n.tts[nextID] = p
							p.ttsInFlight = true
							whisper := p.inputWhisper
							n.mu.Unlock()
							tail := append(spliced, p.audio.flushPending(0, 0)...)
							if len(tail) > 0 {
								if err := n.down(ctx, k, frameAudio(audioStream, tail)); err != nil {
									return err
								}
							}
							n.wg.Go(func() {
								if err := n.sendTtsGenerate(p.ctx, nextID, nextText, whisper); err != nil {
									p.cancel()
									return
								}
								n.armTTSWatchdog(p, nextID, nextText, whisper)
							})
							return nil
						}
						p.ttsInFlight = false
						if !p.audioWaiting {
							p.audioWaiting = true
							// Sentence 1 already buffered seconds of audio in the speaker;
							// delay silence keepalive so normal inter-sentence gaps stay 0ms.
							if wasProgress {
								n.waitAudio(p)
							} else {
								n.waitAudioAfter(p, keepaliveDelay(p.audio.duration(), p.audioClockStart(), 1000*time.Millisecond))
							}
						}
						n.mu.Unlock()
						tail := append(spliced, p.audio.flushPending(0, 0)...)
						if len(tail) > 0 {
							if err := n.down(ctx, k, frameAudio(audioStream, tail)); err != nil {
								return err
							}
						}
						return nil
					}
					p.ttsInFlight = false
					if p.ttsID != "" && p.ttsID != p.progressTTS {
						delete(n.tts, p.ttsID)
					}
					if len(spliced) > 0 {
						audioStream := p.audioStream
						sc.StreamId = int64(audioStream)
						sc.MessageId = p.id
						out, err := f.Marshal()
						if err != nil {
							abortBytes := n.prepareAbortListenLocked(p)
							n.mu.Unlock()
							n.sendAbortListen(p, abortBytes)
							return err
						}
						n.mu.Unlock()
						end := append(spliced, p.audio.finish()...)
						if len(end) == len(spliced) {
							end = append(end, p.audio.finishSilence()...)
						}
						if err := n.down(ctx, k, frameAudio(audioStream, end)); err != nil {
							n.mu.Lock()
							p.cancel()
							abortBytes := n.prepareAbortListenLocked(p)
							n.mu.Unlock()
							n.sendAbortListen(p, abortBytes)
							return err
						}
						err = n.down(ctx, k, out)
						var abortBytes []byte
						n.mu.Lock()
						if err != nil {
							abortBytes = n.prepareAbortListenLocked(p)
						} else if sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
							if n.listenTurn == p {
								n.disarmListenLocked()
							}
							reply.Delivered(p.ctx)
						}
						n.mu.Unlock()
						n.sendAbortListen(p, abortBytes)
						return err
					}
				}
				if p.ttsID != "" && p.ttsID != p.progressTTS {
					delete(n.tts, p.ttsID)
				}
				if msgID := sc.GetMessageId(); msgID != "" && msgID != p.progressTTS {
					delete(n.tts, msgID)
				}
				if p.fastAudioCaptureID != "" && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
					n.finishFastAudioCaptureLocked(p)
				}
				audioStream := p.audioStream
				sc.StreamId = int64(audioStream)
				sc.MessageId = p.id
				finalSpeech := !p.streaming || !p.audioIsProgress
				out, err := f.Marshal()
				if err != nil {
					if len(closeAbortBytes) == 0 {
						closeAbortBytes = n.prepareAbortListenLocked(p)
					}
					n.mu.Unlock()
					n.sendAbortListen(p, closeAbortBytes)
					return err
				}
				n.mu.Unlock()
				n.sendAbortListen(p, closeAbortBytes)
				end := p.audio.finish()
				if len(end) == 0 {
					end = p.audio.finishSilence()
				}
				if err := n.down(ctx, k, frameAudio(audioStream, end)); err != nil {
					n.mu.Lock()
					abortBytes := n.prepareAbortListenLocked(p)
					n.mu.Unlock()
					n.sendAbortListen(p, abortBytes)
					return err
				}
				err = n.down(ctx, k, out)
				var abortBytes []byte
				n.mu.Lock()
				if err != nil {
					abortBytes = n.prepareAbortListenLocked(p)
				} else if finalSpeech && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
					if n.listenTurn == p {
						n.disarmListenLocked()
					}
					reply.Delivered(p.ctx)
				}
				n.mu.Unlock()
				n.sendAbortListen(p, abortBytes)
				return err
			}
			finalSpeech := sc.GetClose() != nil && (!p.streaming || !p.audioIsProgress)
			if sc.GetClose() != nil {
				if p.fastAudioCaptureID != "" && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
					n.finishFastAudioCaptureLocked(p)
				}
				if finalSpeech {
					if p.ttsID != "" && p.ttsID != p.progressTTS {
						delete(n.tts, p.ttsID)
					}
					if msgID := sc.GetMessageId(); msgID != "" && msgID != p.progressTTS {
						delete(n.tts, msgID)
					}
				}
			}
			sc.MessageId = p.id
			out, err := f.Marshal()
			if err != nil {
				if len(closeAbortBytes) == 0 {
					closeAbortBytes = n.prepareAbortListenLocked(p)
				}
				n.mu.Unlock()
				n.sendAbortListen(p, closeAbortBytes)
				return err
			}
			n.mu.Unlock()
			n.sendAbortListen(p, closeAbortBytes)
			err = n.down(ctx, k, out)
			var abortBytes []byte
			var finishPlaybackBase *deferred.TDeferedAliceResponseProto_TBaseResponse
			deliverReply := false
			n.mu.Lock()
			if err != nil {
				abortBytes = n.prepareAbortListenLocked(p)
			} else if finalSpeech && sc.GetClose().GetReason() == stream.TStreamControl_TActionClose_OK {
				if n.listenTurn == p {
					n.disarmListenLocked()
				}
				n.notify(p, "speech.finished")
				if p.afterSpeech {
					finishPlaybackBase = n.takeFinishPlaybackLocked(p)
				}
				deliverReply = true
			}
			n.mu.Unlock()
			if finishPlaybackBase != nil {
				err = n.writeDeferredPart(p, finishPlaybackBase, "", true)
				if err == nil {
					n.notify(p, "media.changed")
				}
			}
			if deliverReply && err == nil {
				reply.Delivered(p.ctx)
			}
			n.sendAbortListen(p, abortBytes)
			return err
		}
		drop := original != nil && original.local && (original.header.StreamId == nil || sc.GetStreamId() != original.header.GetStreamId())
		n.mu.Unlock()
		if drop {
			return nil
		}
		return n.down(ctx, k, data)
	}
	e := f.Server.GetEvent()
	if e == nil {
		return n.down(ctx, k, data)
	}

	n.mu.Lock()
	if f.Kind() == "TtsSpeak" {
		delete(n.streams, uint32(e.GetHeader().GetStreamId()))
		delete(n.blocked, uint32(e.GetHeader().GetStreamId()))
	}
	var p *nativeRequest
	var isTTS bool
	if hasResolved {
		p, isTTS = resolvedP, resolvedTTS
	} else {
		p, isTTS = n.findLocked(e.GetHeader())
	}
	cloudResp := e.GetAliceResponse()
	if p == nil {
		n.mu.Unlock()
		if cloudResp != nil {
			logCloudShape(false, cloudResp)
		}
		return n.down(ctx, k, data)
	}
	if p.speech != nil && !isTTS && e.GetInputStartAck() != nil {
		n.mu.Unlock()
		return nil
	}
	if isTTS {
		if p.canceled {
			if e.GetTtsSpeak() != nil {
				n.blocked[uint32(e.GetHeader().GetStreamId())] = p
			}
			n.mu.Unlock()
			return nil
		}
		if e.GetEventException() != nil {
			h := e.GetHeader()
			ref := h.GetSubRequestRef()
			if p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && (p.spec.preTTSID == h.GetRefMessageId() || p.spec.preTTSID == ref.GetMessageId() || p.spec.preTTSID == ref.GetRequestId()) {
				failedSpec := p.spec
				failedText := p.spec.preTTSText
				delete(n.tts, p.spec.preTTSID)
				if p.spec.preTTSStream != 0 {
					delete(n.streams, p.spec.preTTSStream)
				}
				p.spec.preTTSID = ""
				p.spec.preTTSText = ""
				p.spec.preTTSStream = 0
				p.spec.preTTSSpeak = nil
				p.spec.preTTSBuf = nil
				p.spec.preTTSBytes = 0
				p.spec.preTTSClosed = false
				n.mu.Unlock()
				if failedText != "" && !failedSpec.aborted.Load() {
					failedSpec.requeueOrDispatchPreChunks([]string{failedText})
				}
				return nil
			}
			if p.spec != nil && p.spec.preNextTTSID != "" && (p.spec.preNextTTSID == h.GetRefMessageId() || p.spec.preNextTTSID == ref.GetMessageId() || p.spec.preNextTTSID == ref.GetRequestId()) {
				failedSpec := p.spec
				failedText := p.spec.preNextTTSText
				delete(n.tts, p.spec.preNextTTSID)
				if p.spec.preNextTTSStream != 0 {
					delete(n.streams, p.spec.preNextTTSStream)
				}
				p.spec.preNextTTSID = ""
				p.spec.preNextTTSText = ""
				p.spec.preNextTTSStream = 0
				p.spec.preNextTTSBuf = nil
				p.spec.preNextTTSBytes = 0
				p.spec.preNextTTSReady = false
				p.spec.preNextTTSClosed = false
				n.mu.Unlock()
				if failedText != "" && !failedSpec.aborted.Load() {
					failedSpec.requeueOrDispatchPreChunks([]string{failedText})
				}
				return nil
			}
			if p.nextTTSID != "" && (p.nextTTSID == h.GetRefMessageId() || p.nextTTSID == ref.GetMessageId() || p.nextTTSID == ref.GetRequestId()) {
				delete(n.tts, p.nextTTSID)
				if p.nextTTSStream != 0 {
					delete(n.streams, p.nextTTSStream)
				}
				p.nextTTSID = ""
				p.nextTTSText = ""
				p.nextTTSStream = 0
				p.nextTTSBuf = nil
				p.nextTTSBytes = 0
				p.nextTTSReady = false
				p.nextTTSClosed = false
				n.mu.Unlock()
				return nil
			}
			current := p.ttsID == h.GetRefMessageId() || p.ttsID == ref.GetMessageId() || p.ttsID == ref.GetRequestId()
			// The progress synthesis can already be finished while its ID is still current.
			if !current || (p.ttsID == p.progressTTS && p.audioWaiting) {
				n.mu.Unlock()
				return nil
			}
			n.finishListening(p)
			p.canceled = true
			p.cancel()
			abortBytes := n.prepareAbortListenLocked(p)
			n.takeCloudLocked(p, true)
			e.Header.RefMessageId = p.id
			if ref := e.Header.SubRequestRef; ref != nil {
				ref.MessageId = p.id
				ref.RequestId = p.requestID
			}
			n.mu.Unlock()
			n.sendAbortListen(p, abortBytes)
			out, err := f.Marshal()
			if err != nil {
				return err
			}
			return n.down(ctx, k, out)
		}
		var isProgressSpeak bool
		if e.GetTtsSpeak() != nil {
			h := e.GetHeader()
			ref := h.GetSubRequestRef()
			isProgressSpeak = p.progressTTS != "" && (p.progressTTS == h.GetRefMessageId() || p.progressTTS == ref.GetMessageId() || p.progressTTS == ref.GetRequestId())
			if p.spec != nil && p.spec.preTTSID != "" && !p.spec.preTTSUsed && (p.spec.preTTSID == h.GetRefMessageId() || p.spec.preTTSID == ref.GetMessageId() || p.spec.preTTSID == ref.GetRequestId()) {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					failedSpec := p.spec
					failedText := p.spec.preTTSText
					delete(n.tts, p.spec.preTTSID)
					p.spec.preTTSID = ""
					p.spec.preTTSText = ""
					n.mu.Unlock()
					if failedText != "" && !failedSpec.aborted.Load() {
						failedSpec.requeueOrDispatchPreChunks([]string{failedText})
					}
					return nil
				}
				p.spec.preTTSStream = uint32(h.GetStreamId())
				p.spec.preTTSSpeak = proto.Clone(f.Server).(*server.TServerMessage)
				n.streams[p.spec.preTTSStream] = p
				n.mu.Unlock()
				return nil
			}
			if p.spec != nil && p.spec.preNextTTSID != "" && (p.spec.preNextTTSID == h.GetRefMessageId() || p.spec.preNextTTSID == ref.GetMessageId() || p.spec.preNextTTSID == ref.GetRequestId()) {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					failedSpec := p.spec
					failedText := p.spec.preNextTTSText
					delete(n.tts, p.spec.preNextTTSID)
					p.spec.preNextTTSID = ""
					p.spec.preNextTTSText = ""
					p.spec.preNextTTSReady = false
					n.mu.Unlock()
					if failedText != "" && !failedSpec.aborted.Load() {
						failedSpec.requeueOrDispatchPreChunks([]string{failedText})
					}
					return nil
				}
				p.spec.preNextTTSStream = uint32(h.GetStreamId())
				p.spec.preNextTTSReady = true
				n.streams[p.spec.preNextTTSStream] = p
				n.mu.Unlock()
				return nil
			}
			if p.earlyStream && p.nextTTSID != "" && (p.nextTTSID == h.GetRefMessageId() || p.nextTTSID == ref.GetMessageId() || p.nextTTSID == ref.GetRequestId()) {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					delete(n.tts, p.nextTTSID)
					p.nextTTSID = ""
					p.nextTTSText = ""
					p.nextTTSReady = false
					n.mu.Unlock()
					return nil
				}
				p.nextTTSStream = uint32(h.GetStreamId())
				p.nextTTSReady = true
				n.streams[p.nextTTSStream] = p
				n.mu.Unlock()
				return nil
			}
		}
		e.Header.RefMessageId = p.id
		if ref := e.Header.SubRequestRef; ref != nil {
			ref.MessageId = p.id
			ref.RequestId = p.requestID
		}
		ttsReadyLog := false
		var ttsReadyFmt string
		var ttsReadyStream int64
		if e.GetTtsSpeak() != nil {
			p.ttsSpeakID = p.ttsID
			if p.ttsID != p.progressTTS && p.firstTTSAt.IsZero() && p.firstSpeechAt.IsZero() {
				n.notify(p, "speech.started")
			}
			if e.GetTtsSpeak().GetFormat() == "audio/opus" {
				if n.getOpusPrimer() == nil && p.primerSpeak == nil {
					p.primerSpeak = proto.Clone(f.Server).(*server.TServerMessage)
				}
				if p.cueCaptureID != "" && p.ttsID == p.cueCaptureID {
					p.cueCaptureSpeak = proto.Clone(f.Server).(*server.TServerMessage)
					p.cueCaptureStream = uint32(e.Header.GetStreamId())
				}
				if p.fastAudioCaptureID != "" && p.ttsID == p.fastAudioCaptureID {
					p.fastAudioCaptureSpeak = proto.Clone(f.Server).(*server.TServerMessage)
					p.fastAudioCaptureStream = uint32(e.Header.GetStreamId())
				}
			}
			n.streams[uint32(e.Header.GetStreamId())] = p
			if p.streaming || p.markedTTS {
				if e.GetTtsSpeak().GetFormat() != "audio/opus" {
					p.cancel()
					abortBytes := n.prepareAbortListenLocked(p)
					n.mu.Unlock()
					n.sendAbortListen(p, abortBytes)
					return errors.New("joining speech segments requires Opus")
				}
				p.audioIsProgress = isProgressSpeak
				if !p.audioIsProgress && p.firstTTSAt.IsZero() {
					p.firstTTSAt = time.Now()
				}
				if !p.audioStarted && !p.audioIsProgress {
					p.audio.leadInFrames = audioLeadInFrames(p.musicPlaying)
				}
				p.audio.next()
				p.audio.source.discardAudio = p.audioIsProgress
				if p.audioStarted {
					p.audioWaiting = false
					p.audioWaitGen++
					n.mu.Unlock()
					return nil
				}
				p.audioStream = uint32(e.Header.GetStreamId())
				p.audioStarted = true
				if p.audioOpenedAt.IsZero() {
					p.audioOpenedAt = time.Now()
				}
				var prefetchID, prefetchText string
				whisper := p.inputWhisper
				if p.earlyStream && p.nextTTSID == "" && len(p.ttsQueue) > 0 {
					prefetchText = strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
					prefetchID = newID()
					p.nextTTSID = prefetchID
					p.nextTTSText = prefetchText
					n.tts[prefetchID] = p
				}
				if prefetchID != "" {
					n.wg.Go(func() {
						if err := n.sendTtsGenerate(p.ctx, prefetchID, prefetchText, whisper); err != nil {
							p.clearNextTTS(n, prefetchID)
						}
					})
				}
			} else if p.firstTTSAt.IsZero() {
				p.firstTTSAt = time.Now()
			}
			ttsReadyLog = true
			ttsReadyFmt = e.GetTtsSpeak().GetFormat()
			ttsReadyStream = e.Header.GetStreamId()
		}
		n.mu.Unlock()
		out, err := f.Marshal()
		if err != nil {
			return err
		}
		err = n.down(ctx, k, out)
		if ttsReadyLog {
			slog.Info("native_tts_ready", "request", p.reqTag(), "format", ttsReadyFmt, "stream", ttsReadyStream)
		}
		return err
	}

	if f.Kind() == "TtsSpeak" {
		p.ttsStarted = true
		stream := uint32(e.GetHeader().GetStreamId())
		if n.cloudStreams[stream] == nil && !p.local && !p.canceled {
			n.cloudStreams[stream] = p
		}
		if p.local || p.canceled {
			n.blocked[stream] = p
		}
	}
	if p.local || p.canceled {
		n.mu.Unlock()
		if cloudResp != nil {
			logCloudShape(true, cloudResp)
		}
		return nil
	}
	if r := cloudResp; r != nil && p.cloud && !p.ttsStarted && canReplaceResponse(r) {
		text := ""
		for _, card := range r.GetResponse().GetCards() {
			text += card.GetText() + " "
		}
		if strings.TrimSpace(text) == "" {
			text = r.GetVoiceResponse().GetOutputSpeech().GetText()
		}

		if resolver, ok := n.resolver.(FallbackResolver); ok && n.isRefusal(text) {
			p.local = true
			if n.OnRoute != nil {
				n.OnRoute(p.id, "llm")
			}
			useStream := n.streamingTTSEnabled() && !ShouldUsePerRequestTTSMarkup(p.text)
			if !useStream {
				p.ttsID = newID()
				n.tts[p.ttsID] = p
			} else {
				p.listenOnStreamStart = true
			}
			query := p.text
			fbStart := time.Now()
			p.turnStarted = fbStart
			n.mu.Unlock()
			n.wg.Go(func() {
				fbCtx := llm.WithTraceTag(p.ctx, p.reqTag())
				fbCtx = llm.WithResponseTelemetry(fbCtx, func(rt llm.ResponseTelemetry) {
					p.setTelemetry(rt)
				})
				var splitter *sentenceSplitter
				var firstDelta time.Time
				if useStream {
					splitter = &sentenceSplitter{}
					fbCtx = llm.WithWebSearchStart(fbCtx, func() {
						p.webSearchSeen.Store(true)
						n.triggerWebSearchCue(p)
					})
					fbCtx = llm.WithTextDelta(fbCtx, func(delta string) {
						if delta != "" {
							p.firstDeltaSeen.Store(true)
							if firstDelta.IsZero() {
								firstDelta = time.Now()
							}
						}
						for _, chunk := range splitter.Feed(delta) {
							n.enqueueStreamSpeech(p, chunk)
						}
					})
					fbCtx = llm.WithTextDone(fbCtx, func() {
						if rem, _, _ := splitter.Flush(); rem != "" {
							n.enqueueStreamSpeech(p, rem)
						}
					})
				} else {
					fbCtx = llm.WithWebSearchStart(fbCtx, func() {
						p.webSearchSeen.Store(true)
					})
				}
				result, err := resolver.Fallback(fbCtx, query)
				if p.ctx.Err() != nil {
					return
				}
				if errors.Is(err, context.Canceled) {
					n.discardStale(p)
					return
				}
				if err != nil {
					n.discardSound(p)
					result.Answer = "Сейчас не получилось получить ответ локальной модели."
				}
				n.mu.Lock()
				earlyStream := p.earlyStream
				if !earlyStream && p.ttsID == "" {
					p.ttsID = newID()
					n.tts[p.ttsID] = p
				}
				firstTTS := p.firstTTSAt
				n.mu.Unlock()
				if earlyStream {
					var rem string
					if err != nil {
						rem = result.Answer
					} else if splitter != nil {
						rem, _, _ = splitter.Flush()
					}
					voice := speechText(result.Answer)
					if finishErr := n.finishEarlyStream(p, result.Answer, voice, rem); finishErr != nil {
						p.cancel()
						slog.Warn("native_reply_failed", "request", p.reqTag())
					}
				} else {
					_ = n.sendCancel(p.ctx, p.id)
					if err := n.reply(p, result); err != nil {
						slog.Warn("native_reply_failed", "request", p.reqTag())
					}
				}
				n.recordTurnMetric(p, "llm", query, earlyStream, false, 0, fbStart, firstDelta, firstTTS)
				slog.Info("native_fallback", "request", p.reqTag(), "route", "llm", "streaming_tts", earlyStream)
			})
			return nil
		}
		// A text-only cloud answer has no audio stream for the speaker.
		// Use the normal reply path only for a bare text card without actions.
		if p.speech != nil && !r.GetVoiceResponse().GetHasVoiceResponse() && len(r.GetResponse().GetDirectives()) == 0 && strings.TrimSpace(text) != "" {
			p.local = true
			p.ttsID = newID()
			n.tts[p.ttsID] = p
			n.mu.Unlock()
			n.wg.Go(func() {
				if err := n.reply(p, Resolution{Route: "yandex", Answer: strings.TrimSpace(text)}); err != nil {
					p.cancel()
				}
			})
			return nil
		}
	}
	emptyFinal := false
	var logServerReady bool
	var logAgg, logFinal bool
	var logAsr *asrproto.TAsrResult
	var logAggregate *asrcommon.TAggregatedRecognition
	reqTag := p.reqTag()
	switch f.Kind() {
	case "ServerRequestReady":
		logServerReady = true
	case "AsrResult":
		asr := e.GetAsrResult()
		aggregate := asr.GetAggregatedRecognition()
		if aggregate != nil && (!p.aggregateSeen || (aggregate.GetIsFinal() && !p.aggregateFinalSeen)) {
			p.aggregateSeen = true
			p.aggregateFinalSeen = p.aggregateFinalSeen || aggregate.GetIsFinal()
			logAgg = true
			logAsr = asr
			logAggregate = aggregate
		}
		if asr.GetEndOfUtt() {
			p.inputTiming.final = time.Now()
			n.finishListening(p)
			p.final = true
			if p.specTimerCancel != nil {
				p.specTimerCancel()
				p.specTimerCancel = nil
			}
			if p.specCancelGraceCancel != nil {
				p.specCancelGraceCancel()
				p.specCancelGraceCancel = nil
			}
			logFinal = true
			logAsr = asr
			logAggregate = aggregate
		}
		if asr.GetEndOfUtt() && len(asr.GetRecognition()) > 0 {
			p.text = extractAsrRecognition(asr)
		} else if !asr.GetEndOfUtt() && asr.GetResponseCode() == asrcommon.EAsrResponseCode_OK && n.speculativeASREnabled() {
			n.handleSpeculativePartialLocked(p, asr)
		}
		emptyFinal = !p.started && asr.GetEndOfUtt() && asr.GetResponseCode() == asrcommon.EAsrResponseCode_OK && strings.TrimSpace(p.text) == ""
		if emptyFinal && !p.isText {
			p.emptyVoice = true
		}

	}
	keepBareWakeListen := n.bareWakeListenLocked(p)
	n.mu.Unlock()
	if logServerReady {
		slog.Info("native_server_ready", "request", reqTag)
	}
	if logAgg {
		slog.Info("native_asr_aggregate", "request", reqTag, "end_of_utt", logAsr.GetEndOfUtt(), "aggregate_present", true, "aggregate_final", logAggregate.GetIsFinal(), "aggregate_index", logAggregate.GetIndex(), "aggregate_text_bytes", len(logAggregate.GetRecognizedText()))
	}
	if logFinal {
		slog.Info("native_asr_final", "request", reqTag, "hypotheses", len(logAsr.GetRecognition()), "code", logAsr.GetResponseCode().String(), "aggregate_present", logAggregate != nil, "aggregate_final", logAggregate.GetIsFinal(), "aggregate_index", logAggregate.GetIndex(), "aggregate_text_bytes", len(logAggregate.GetRecognizedText()))
	}
	if cloudResp != nil {
		logCloudShape(true, cloudResp)
	}
	if emptyFinal {
		if listener, ok := n.resolver.(interface{ EmptyInput(context.Context) }); ok {
			listener.EmptyInput(p.ctx)
		}
	}
	n.maybeResolve(p)
	// Limit policy changes to replies correlated to this input. Unknown
	// events, pushes and unmodified frames pass through byte-for-byte.
	// Preserve Yandex's ShouldListen=true on empty/bare wake turns so the user
	// can speak their request right away without saying "Алиса" twice.
	if !n.ShouldListen && !keepBareWakeListen && suppressCloudListen(e) {
		out, err := f.Marshal()
		if err != nil {
			return err
		}
		data = out
		slog.Info("native_cloud_listen_suppressed", "request", requestTag(p.id), "event", f.Kind())
	}
	if err := n.down(ctx, k, data); err != nil {
		return err
	}
	n.captureCloud(p, e)
	return nil
}
func (n *Native) maybeResolve(p *nativeRequest) {
	n.mu.Lock()
	if p.started || p.canceled || (strings.TrimSpace(p.text) == "" && !p.final) {
		n.mu.Unlock()
		return
	}
	p.started = true
	turnStarted := time.Now()
	p.turnStarted = turnStarted
	audioInput, timing := p.audioInput, p.inputTiming
	audioInputBytes := p.audioInputBytes
	p.inputTiming = speechTiming{}
	p.audioInput = nil
	p.audioInputBytes = 0
	ws := p.whisperStream
	p.whisperStream = nil
	p.audioInputDone = true
	if p.header != nil && p.header.StreamId != nil && n.micStreams[p.header.GetStreamId()] == p {
		delete(n.micStreams, p.header.GetStreamId())
	}
	text := p.text
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	if p.specCancelGraceCancel != nil {
		p.specCancelGraceCancel()
		p.specCancelGraceCancel = nil
	}
	// Keep p.spec intact until either spec miss cleans it up under n.mu or
	// promoteSpecPreTTS hands off preTTSID/preNextTTSID atomically under serverMu+mu.
	spec := p.spec
	n.mu.Unlock()
	n.wg.Go(func() {
		if n.DecisionDelay > 0 {
			select {
			case <-time.After(n.DecisionDelay):
			case <-p.ctx.Done():
				n.mu.Lock()
				n.stopSpecLocked(p)
				n.mu.Unlock()
				return
			}
		}
		result := Resolution{Route: "yandex"}
		var err error
		var splitter *sentenceSplitter
		var decideMS int64
		var firstDelta time.Time
		specHit := false

		startParallelWhisper := func() {
			if !n.autoWhisperEnabled() || strings.TrimSpace(text) == "" || (ws == nil && len(audioInput) == 0) {
				audioInput = nil
				ws = nil
				return
			}
			rawAudio := audioInput
			inputBytes := audioInputBytes
			streamDec := ws
			localTiming := timing
			audioInput = nil
			audioInputBytes = 0
			ws = nil
			done := make(chan struct{})
			n.mu.Lock()
			if p.whisperDone != nil {
				n.mu.Unlock()
				return
			}
			p.whisperDone = done
			n.mu.Unlock()
			n.wg.Go(func() {
				defer close(done)
				if p.ctx.Err() != nil {
					return
				}
				if inputBytes == 0 {
					inputBytes = len(rawAudio)
				}
				var m whisperMetrics
				var diag whisperDiag
				var decErr error
				if streamDec != nil {
					m, diag, decErr = streamDec.FinishWithTiming(&localTiming, p.reqTag())
				} else {
					var decoder platformaudio.Decoder
					decoder.PageDone = localTiming.pageDone
					var pcm []float32
					pcm, decErr = decoder.Feed(rawAudio, true, maxWhisperSamples)
					if decErr == nil {
						localTiming.report(p.reqTag(), pcm, len(rawAudio))
						m = acousticWhisper(pcm)
						diag.PCMMS = len(pcm) * 1000 / 16000
					}
				}
				if p.ctx.Err() != nil {
					return
				}
				if decErr == nil {
					eff, usedTail := selectWhisperMetrics(m, diag)
					w, suppressed := effectiveWhisper(eff)
					n.mu.Lock()
					p.inputWhisper = w
					n.mu.Unlock()
					slog.Info("acoustic_whisper", "request", p.reqTag(), "whisper", w, "raw_whisper", eff.Whisper, "low_contrast", eff.LowContrast, "suppressed", suppressed, "used_tail", usedTail, "snr_db", math.Round(eff.SNRDB*10)/10, "active_frames", eff.Active, "active_ratio", math.Round(eff.ActiveRatio*1000)/1000, "voiced_run", eff.MaxVoicedRun, "voiced_strong", eff.VoicedStrong, "r1", math.Round(eff.MedianR1*1000)/1000, "zcr", eff.ZCR, "periodicity", eff.Periodicity, "voiced_fraction", eff.Voiced, "pcm_ms", diag.PCMMS, "streams", diag.Streams)
				} else {
					slog.Info("acoustic_whisper_unavailable", "request", p.reqTag(), "audio_bytes", inputBytes, "reason", decErr.Error())
				}
			})
		}

		if spec != nil {
			finalNorm := normalizeSpecText(text)
			finalCanon := canonicalSpecKey(text)
			matched := !spec.aborted.Load() && finalNorm == spec.norm
			if !matched && !spec.aborted.Load() && specCanonMatch(finalCanon, spec.canonical) && !ShouldUsePerRequestTTSMarkup(text) {
				if specRes, ok := n.resolver.(speculativeResolver); ok {
					finalDecision := specRes.PreviewRoute(p.ctx, text)
					wsMatch := !n.smartWebSearchEnabled() || (skipWebSearchForSmartMode(text, nil) == skipWebSearchForSmartMode(spec.text, nil))
					if finalDecision.Route == spec.decision.Route &&
						finalDecision.Rule == spec.decision.Rule &&
						wsMatch {
						matched = true
					}
				}
			}
			if matched {
				specHit = true
			} else {
				slog.Info("native_speculative_miss", "request", p.reqTag(), "partial_bytes", len(spec.text), "final_bytes", len(text), "elapsed_ms", turnStarted.Sub(spec.started).Milliseconds())
				n.mu.Lock()
				n.cleanupSpecPreTTSLocked(spec)
				if p.spec == spec {
					p.spec = nil
				}
				n.mu.Unlock()
				spec.abort()
				spec = nil
			}
		}

		if p.speech != nil && text == "" {
			result = Resolution{Route: "stt_failed", Answer: "Не удалось распознать речь."}
		} else if p.offline() || n.voice.Offline() {
			result = Resolution{Route: "offline"}
			if engine, ok := n.resolver.(*Engine); ok {
				result, err = engine.resolveOffline(p.ctx, text)
			}
		} else if n.resolver != nil && strings.TrimSpace(text) != "" {
			if specHit {
				n.mu.Lock()
				hasPreTTS := spec.preTTSID != ""
				whisperChecked := spec.whisperChecked
				specWhisper := spec.whisper
				specSnapPCMMS := spec.whisperSnapPCMMS
				specSnapActive := spec.whisperSnapActive
				specSnapFrames := spec.whisperSnapFrames
				n.mu.Unlock()

				// When speculative Pre-TTS was synthesized mid-utterance, reuse the
				// snapshot whisper verdict directly when <25 active speech frames
				// (250ms of actual speech; trailing EPD silence adds 0 active frames)
				// arrived since snapshot. Otherwise run incremental FinishWithTiming
				// (<1ms) so a pre-roll snapshot never plays loud Pre-TTS over a whisper.
				const maxReuseActiveFramesDelta = 25
				if hasPreTTS && n.autoWhisperEnabled() && (ws != nil || len(audioInput) > 0) {
					skipSyncWhisper := false
					if whisperChecked && ws != nil {
						if specSnapFrames > 0 {
							if curActive, newActive, ok := ws.ActiveSpeechFramesSince(specSnapFrames); ok &&
								newActive < maxReuseActiveFramesDelta &&
								absInt(curActive-specSnapActive) < maxReuseActiveFramesDelta {
								skipSyncWhisper = true
								slog.Info("acoustic_whisper_reused", "request", p.reqTag(), "whisper", specWhisper, "snap_active", specSnapActive, "final_active", curActive, "new_active", newActive)
							}
						} else if curPCMMS, ok := ws.DrainPCMMS(); ok && curPCMMS-specSnapPCMMS < 400 {
							skipSyncWhisper = true
							slog.Info("acoustic_whisper_reused", "request", p.reqTag(), "whisper", specWhisper, "snap_pcm_ms", specSnapPCMMS, "final_pcm_ms", curPCMMS)
						}
					}
					if skipSyncWhisper {
						n.mu.Lock()
						p.inputWhisper = specWhisper
						n.mu.Unlock()
						audioInput = nil
						audioInputBytes = 0
						ws = nil
					} else {
						var m whisperMetrics
						var diag whisperDiag
						var decErr error
						if ws != nil {
							m, diag, decErr = ws.FinishWithTiming(&timing, p.reqTag())
						} else {
							var decoder platformaudio.Decoder
							decoder.PageDone = timing.pageDone
							var pcm []float32
							pcm, decErr = decoder.Feed(audioInput, true, maxWhisperSamples)
							if decErr == nil {
								timing.report(p.reqTag(), pcm, len(audioInput))
								m = acousticWhisper(pcm)
								diag.PCMMS = len(pcm) * 1000 / 16000
							}
						}
						audioInput = nil
						audioInputBytes = 0
						ws = nil
						if decErr == nil {
							eff, usedTail := selectWhisperMetrics(m, diag)
							w, suppressed := effectiveWhisper(eff)
							slog.Info("acoustic_whisper", "request", p.reqTag(), "whisper", w, "raw_whisper", eff.Whisper, "low_contrast", eff.LowContrast, "suppressed", suppressed, "used_tail", usedTail, "snr_db", math.Round(eff.SNRDB*10)/10, "active_frames", eff.Active, "active_ratio", math.Round(eff.ActiveRatio*1000)/1000, "voiced_run", eff.MaxVoicedRun, "voiced_strong", eff.VoicedStrong, "r1", math.Round(eff.MedianR1*1000)/1000, "zcr", eff.ZCR, "periodicity", eff.Periodicity, "voiced_fraction", eff.Voiced, "pcm_ms", diag.PCMMS, "streams", diag.Streams, "pre_tts_whisper", specWhisper)
							var requeue []string
							n.mu.Lock()
							p.inputWhisper = w
							whisperChecked = true
							if w != specWhisper {
								// Discard mismatched pre-TTS and requeue its text so the
								// reply is synthesized with the final whisper mode.
								if spec.preTTSText != "" {
									requeue = append(requeue, spec.preTTSText)
								}
								if spec.preNextTTSText != "" {
									requeue = append(requeue, spec.preNextTTSText)
								}
								n.cleanupSpecPreTTSLocked(spec)
								if p.spec == spec {
									p.spec = nil
								}
								hasPreTTS = false
							}
							n.mu.Unlock()
							if len(requeue) > 0 {
								spec.requeueOrDispatchPreChunks(requeue)
							}
						} else {
							slog.Info("acoustic_whisper_unavailable", "request", p.reqTag(), "reason", decErr.Error(), "pre_tts_whisper", specWhisper)
							if whisperChecked {
								n.mu.Lock()
								p.inputWhisper = specWhisper
								n.mu.Unlock()
							}
						}
					}
				} else {
					n.mu.Lock()
					if !hasPreTTS && p.spec == spec {
						p.spec = nil
					}
					if whisperChecked {
						p.inputWhisper = specWhisper
						audioInput = nil
						audioInputBytes = 0
						ws = nil
					}
					n.mu.Unlock()
					if !whisperChecked {
						startParallelWhisper()
					}
				}
				slog.Info("native_speculative_hit", "request", p.reqTag(), "route", spec.decision.Route, "headstart_ms", turnStarted.Sub(spec.started).Milliseconds())
				specAlreadyDone := false
				select {
				case <-spec.done:
					specAlreadyDone = true
					result, err = spec.result, spec.err
					firstDelta = spec.firstDeltaTime()
				default:
				}
				if spec.webSearchStarted.Load() {
					p.webSearchSeen.Store(true)
				}
				if hasPreTTS {
					splitter = spec.preSplitter
					promoted := n.promoteSpecPreTTS(p, spec, specAlreadyDone)
					if promoted {
						p.firstDeltaSeen.Store(true)
						queued := spec.attachPreChunks(func(chunk string) {
							p.firstDeltaSeen.Store(true)
							n.enqueueStreamSpeech(p, chunk)
						})
						for _, chunk := range queued {
							n.enqueueStreamSpeech(p, chunk)
						}
						if !specAlreadyDone {
							select {
							case <-spec.done:
								result, err = spec.result, spec.err
								firstDelta = spec.firstDeltaTime()
							case <-p.ctx.Done():
								spec.abort()
								return
							}
						}
					} else {
						hasPreTTS = false
					}
				}
				if !hasPreTTS && !specAlreadyDone {
					if p.ctx.Err() != nil {
						spec.abort()
						return
					}
					useStream := spec.decision.Route == "llm" && n.canStream(p) && !ShouldUsePerRequestTTSMarkup(text)
					if n.ProgressAfter > 0 || useStream {
						n.mu.Lock()
						p.listenOnStreamStart = p.speech == nil || n.voice.Mode != VoiceCloud
						if useStream && p.streamStart.IsZero() {
							p.streamStart = time.Now()
						}
						n.mu.Unlock()
					}
					stop := func() {}
					if p.speech == nil && n.ProgressAfter > 0 {
						stop = n.progress(p)
					}
					stopEarlyCue := func() {}
					if useStream {
						stopEarlyCue = n.startEarlyCueTimer(p, text)
						spec.attachWebSearch(func() {
							p.webSearchSeen.Store(true)
							stopEarlyCue()
							n.triggerWebSearchCue(p)
						})
						if spec.preSplitter != nil {
							splitter = spec.preSplitter
							queued := spec.attachPreChunks(func(chunk string) {
								p.firstDeltaSeen.Store(true)
								stopEarlyCue()
								n.enqueueStreamSpeech(p, chunk)
							})
							for _, chunk := range queued {
								p.firstDeltaSeen.Store(true)
								stopEarlyCue()
								n.enqueueStreamSpeech(p, chunk)
							}
						} else {
							splitter = &sentenceSplitter{}
							spec.attachDelta(func(delta string) {
								if delta != "" {
									p.firstDeltaSeen.Store(true)
									stopEarlyCue()
								}
								for _, chunk := range splitter.Feed(delta) {
									n.enqueueStreamSpeech(p, chunk)
								}
							})
						}
					}
					select {
					case <-spec.done:
						result, err = spec.result, spec.err
						firstDelta = spec.firstDeltaTime()
					case <-p.ctx.Done():
						stopEarlyCue()
						spec.abort()
						stop()
						return
					}
					stopEarlyCue()
					stop()
				}
				if spec.webSearchStarted.Load() {
					p.webSearchSeen.Store(true)
				}
				p.setTelemetry(spec.getTelemetry())
				if err == nil {
					if committer, ok := n.resolver.(interface {
						CommitSpeculative(context.Context, string, Resolution)
					}); ok {
						committer.CommitSpeculative(p.ctx, text, result)
					}
				}
			} else if routed, ok := n.resolver.(RoutedResolver); ok {
				decideStart := time.Now()
				traceCtx := llm.WithTraceTag(p.ctx, p.reqTag())
				decision := routed.Decide(traceCtx, text)
				decideMS = time.Since(decideStart).Milliseconds()
				slog.Info("native_route_decision", "request", p.reqTag(), "route", decision.Route, "source", decision.Source, "attempts", decision.Attempts)
				if decision.Route != "yandex" {
					startParallelWhisper()
				} else {
					audioInput = nil
					ws = nil
				}
				useStream := decision.Route == "llm" && n.canStream(p) && decision.Source != "dialogue_retry" && decision.Source != "bridge_configuration" && !ShouldUsePerRequestTTSMarkup(text)
				if (p.speech == nil && decision.Route != "yandex" && decision.Route != "fastpath" && n.ProgressAfter > 0) || useStream {
					n.mu.Lock()
					p.listenOnStreamStart = p.speech == nil || n.voice.Mode != VoiceCloud
					if useStream {
						p.streamStart = time.Now()
					}
					n.mu.Unlock()
				}
				stop := func() {}
				if p.speech == nil && decision.Route != "yandex" && decision.Route != "fastpath" && n.ProgressAfter > 0 {
					stop = n.progress(p)
				}
				stop = sync.OnceFunc(stop)
				resolveCtx := llm.WithResponseTelemetry(traceCtx, func(rt llm.ResponseTelemetry) {
					p.setTelemetry(rt)
					slog.Info("native_stream_usage", "request", p.reqTag(), "input_tokens", rt.InputTokens, "cached_tokens", rt.CachedTokens, "cache_reported", rt.CacheReported, "cache_write_tokens", rt.CacheWriteTokens, "cache_write_reported", rt.CacheWriteReported)
				})
				stopEarlyCue := func() {}
				if useStream {
					splitter = &sentenceSplitter{}
					stopEarlyCue = n.startEarlyCueTimer(p, text)
					resolveCtx = llm.WithWebSearchStart(resolveCtx, func() {
						p.webSearchSeen.Store(true)
						stopEarlyCue()
						n.triggerWebSearchCue(p)
					})
					resolveCtx = llm.WithTextDelta(resolveCtx, func(delta string) {
						if delta != "" {
							p.firstDeltaSeen.Store(true)
							stopEarlyCue()
							if firstDelta.IsZero() {
								firstDelta = time.Now()
								if !p.streamStart.IsZero() {
									slog.Info("native_stream_first_text", "request", p.reqTag(), "elapsed_ms", firstDelta.Sub(p.streamStart).Milliseconds())
								}
							}
						}
						for _, chunk := range splitter.Feed(delta) {
							n.enqueueStreamSpeech(p, chunk)
						}
					})
					resolveCtx = llm.WithTextDone(resolveCtx, func() {
						if rem, _, _ := splitter.Flush(); rem != "" {
							n.enqueueStreamSpeech(p, rem)
						}
					})
				} else {
					resolveCtx = llm.WithWebSearchStart(resolveCtx, func() {
						p.webSearchSeen.Store(true)
					})
				}
				result, err = routed.ResolveDecision(resolveCtx, text, decision)
				stopEarlyCue()
				stop()
			} else {
				startParallelWhisper()
				result, err = n.resolver.Resolve(p.ctx, text)
			}
		}
		if p.ctx.Err() != nil {
			return
		}
		if errors.Is(err, context.Canceled) {
			n.discardStale(p)
			return
		}
		if err != nil {
			n.discardSound(p)
			if result.Route == "recovery" {
				slog.Warn("native_recovery_failed", "request", p.reqTag(), "error", err)
				result.Answer = "Не удалось запланировать аварийное восстановление. Проверьте журнал Quasar Bridge и выполните восстановление по SSH."
			} else if result.Route == "diagnostics" {
				slog.Warn("native_diagnostics_failed", "request", p.reqTag(), "error", err)
				result.Answer = "Не удалось изменить сетевой доступ к веб-интерфейсу. Проверьте журнал Quasar Bridge."
			} else if result.Route == "home" {
				result.Answer = "Не удалось подтвердить выполнение команды в умном доме."
			} else if result.Route == "command" {
				result.Answer = "Не удалось получить ответ от внешней команды."
			} else if result.Route == "service_media" {
				result.Answer = "Не удалось управлять воспроизведением. Проверьте подключение устройства."
			} else if result.Route == "music" {
				slog.Warn("native_music_failed", "request", p.reqTag(), "error", err)
				result.Answer = "Не удалось включить музыку с этой страницы."
			} else {
				result.Route = "llm"
				result.Answer = "Сейчас не получилось получить ответ локальной модели."
			}
		}
		if result.Route == "yandex" {
			n.mu.Lock()
			if p.canceled {
				n.mu.Unlock()
				return
			}
			p.route = result.Route
			if p.streaming {
				if n.OnRoute != nil {
					n.OnRoute(p.id, result.Route)
				}
				// A local player is already open and the cloud request was canceled.
				// Switching executors here would leave two incompatible streams.
				n.finishListening(p)
				p.outputPending = false
				p.canceled = true
				p.cancel()
				abortBytes := n.prepareAbortListenLocked(p)
				n.takeCloudLocked(p, true)
				n.cancel()
				n.mu.Unlock()
				n.sendAbortListen(p, abortBytes)
				slog.Warn("native_cloud_route_after_local_stream", "request", p.reqTag())
				return
			}
			// Keep p.outputPending=true while writing to n.upForTurn outside n.serverMu
			// so ServerFrame never stalls on WAN backpressure and inbound cloud frames
			// keep buffering in exact order until replayCloud runs.
			p.local = false
			p.cloud = true
			gated := p.gated
			inputBytes := p.input
			contBytes := p.continuation
			p.input = nil
			p.continuation = nil
			var writeErr error
			var control []byte
			if gated {
				control = contBytes
				if control == nil {
					control, writeErr = n.makeContinue(p)
				}
			} else if p.speech != nil {
				inputBytes, writeErr = p.textInput()
			}
			n.mu.Unlock()

			if writeErr == nil {
				if gated {
					writeErr = n.upForTurn(p.ctx, websocket.MessageBinary, control)
				} else {
					writeErr = n.upForTurn(p.ctx, websocket.MessageBinary, inputBytes)
					if writeErr == nil && contBytes != nil {
						writeErr = n.upForTurn(p.ctx, websocket.MessageBinary, contBytes)
					}
				}
			}

			n.serverMu.Lock()
			n.mu.Lock()
			if p.canceled {
				p.outputPending = false
				n.takeCloudLocked(p, true)
				n.mu.Unlock()
				n.serverMu.Unlock()
				return
			}
			p.outputPending = false
			frames := n.takeCloudLocked(p, false)
			n.mu.Unlock()
			if n.OnRoute != nil {
				n.OnRoute(p.id, result.Route)
			}
			if writeErr == nil {
				if writeErr = p.ctx.Err(); writeErr == nil {
					writeErr = n.replayCloud(n.writeCtx(), p, frames)
				}
			}
			if writeErr != nil {
				p.cancel()
				n.cancel()
			}
			n.serverMu.Unlock()
			n.recordTurnMetric(p, "yandex", text, false, false, decideMS, turnStarted, time.Time{}, time.Time{})
			slog.Info("native_route", "request", p.reqTag(), "route", "yandex", "sent", writeErr == nil)
			return
		}
		n.serverMu.Lock()
		n.mu.Lock()
		if p.canceled {
			n.mu.Unlock()
			n.serverMu.Unlock()
			return
		}
		p.route = result.Route
		p.outputPending = false
		if n.OnRoute != nil {
			n.OnRoute(p.id, result.Route)
		}
		p.local = true
		p.input = nil
		p.continuation = nil
		n.takeCloudLocked(p, true)
		earlyStream := p.earlyStream
		audioClosed := p.audioClosed
		firstTTS := p.firstTTSAt
		if !p.streaming && !p.silentPlaybackLocked() {
			p.ttsID = newID()
			n.tts[p.ttsID] = p
		}
		n.mu.Unlock()
		n.serverMu.Unlock()
		slog.Info("native_route", "request", p.reqTag(), "route", result.Route)
		if earlyStream {
			if !audioClosed {
				var rem string
				if err != nil {
					// Speak the error message cleanly instead of cutting off in silence.
					rem = result.Answer
				} else if splitter != nil {
					rem, _, _ = splitter.Flush()
				}
				voice := result.Answer
				if result.Route == "llm" {
					voice = speechText(voice)
				}
				if finishErr := n.finishEarlyStream(p, result.Answer, voice, rem); finishErr != nil {
					p.cancel()
					slog.Warn("native_reply_failed", "request", p.reqTag())
				}
			}
			n.recordTurnMetric(p, result.Route, text, true, specHit, decideMS, turnStarted, firstDelta, firstTTS)
			return
		}
		var cancelErrCh chan error
		if p.gated && !p.streaming {
			cancelErrCh = make(chan error, 1)
			n.wg.Go(func() {
				cancelErrCh <- n.sendCancel(p.ctx, p.id)
			})
		}
		if err := n.replyWithCancel(p, result, cancelErrCh); err != nil {
			p.cancel()
			slog.Warn("native_reply_failed", "request", p.reqTag())
		}
		n.recordTurnMetric(p, result.Route, text, false, specHit, decideMS, turnStarted, firstDelta, firstTTS)
	})
}
func (n *Native) sendCancel(ctx context.Context, id string) error {
	m := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: newID()}, Event: &client.TClientMessage_TEvent_CancelRequest{CancelRequest: &cancellation.TCancelRequest{RequestMessageId: id, Reason: &cancellation.TCancelRequest_LocalExecution{LocalExecution: &cancellation.TCancelRequest_TReasonLocalExecution{}}}}}}}
	b, err := (wire.Frame{Client: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.upForTurn(ctx, websocket.MessageBinary, b)
}
func (n *Native) reply(p *nativeRequest, result Resolution) error {
	return n.replyWithCancel(p, result, nil)
}

func (n *Native) replyWithCancel(p *nativeRequest, result Resolution, cancelErrCh <-chan error) error {
	p.private = result.private
	n.mu.Lock()
	p.afterSpeech = p.soundRequest != nil && p.soundRequest.AfterSpeech && p.soundDirective != nil
	n.mu.Unlock()
	if p.afterSpeech {
		reply.SuppressListening(p.ctx)
	}
	text := result.Answer
	voice := text
	speech := result.speech
	if result.Route == "llm" {
		voice = speechText(voice)
		if speech == "" {
			speech = voice
		} else {
			speech = speechText(speech)
		}
	} else if speech == "" {
		speech = text
	}
	if p.streaming {
		if p.spokenPrefix != "" {
			raw := strings.TrimSpace(cmp.Or(result.speech, text))
			if rest, ok := cutSpokenPrefix(raw, p.spokenPrefix); ok {
				speech = rest
			}
		}
		return n.finishDeferred(p, text, voice, speech)
	}
	if p.afterSpeech {
		if cancelErrCh != nil {
			if err := <-cancelErrCh; err != nil {
				return err
			}
		}
		p.responseID = newID()
		if err := n.sendDeferredStart(p); err != nil {
			return err
		}
		if err := n.deferredPart(p, text, voice, false); err != nil {
			return err
		}
		return n.synthesize(p, speech)
	}
	requestID := p.requestID
	if requestID == "" {
		requestID = p.id
	}
	answer := &response.TAliceResponseProto{Header: &response.TAliceResponseProto_THeader{RequestId: new(requestID), ResponseId: new(newID()), DialogId: new(p.dialogID), SequenceNumber: new(p.sequenceNumber)}, VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{OutputSpeech: &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new(voice)}, HasVoiceResponse: true}, Response: &response.TAliceResponseProto_TResponse{Cards: []*response.TAliceResponseProto_TResponse_TCard{{Type: "simple_text", Text: new(text), CardId: new(newID())}}}}
	silentPlayback := n.hasSilentPlayback(p)
	var localAudio []byte
	offline := p.offline() || n.voice.Offline() || result.Route == "stt_failed"
	if offline && !silentPlayback && !p.private {
		if synth, ok := n.extensions.(interface {
			SynthesizeLocal(context.Context, string) ([]byte, error)
		}); ok {
			localAudio, _ = synth.SynthesizeLocal(p.ctx, speech)
		}
	}
	bareWake := n.bareWakeListen(p)
	suppressMusicListen := !bareWake && n.skipListenOnMusicEnabled() && p.musicPlaying && !endsWithQuestion(text)
	allowListen := (n.ShouldListen || bareWake) && !silentPlayback && !suppressMusicListen && reply.ListeningAllowed(p.ctx)
	if offline || (p.speech != nil && n.voice.Mode == VoiceCloud) {
		allowListen = false
	}
	answer.VoiceResponse.ShouldListen = allowListen
	if silentPlayback || (offline && len(localAudio) == 0) {
		answer.VoiceResponse.HasVoiceResponse = false
		answer.VoiceResponse.OutputSpeech.Text = new("")
	}
	answer.Response.Directives = n.takeSound(p)
	if !silentPlayback && p.musicPlaying && len(answer.Response.Directives) == 0 {
		// Hold DIALOG_CHANNEL cleanly while speaking over music so audio focus
		// returns smoothly to CONTENT_CHANNEL at the exact end of TTS.
		answer.Response.Directives = []*directive.TDirective{{Type: "client_action", Name: "tts_play_placeholder"}}
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: answer}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if !p.gated && !p.cloud && p.speech == nil {
		if err := n.ack(p); err != nil {
			return err
		}
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if silentPlayback {
		n.notify(p, "media.changed")
	}
	n.captureDelivered(p, text, true, silentPlayback || hasActionDirectives(answer.Response.Directives), true)
	if cancelErrCh != nil {
		if err := <-cancelErrCh; err != nil {
			return err
		}
	}
	if silentPlayback {
		return nil
	}
	if offline {
		if len(localAudio) > 0 {
			_, err := n.pluginSpeech(p, localAudio)
			return err
		}
		return nil
	}
	if result.fastPath && n.fastAudio != nil && isStaticFastPathPhrase(speech) {
		n.waitWhisperReady(p)
		if err := p.ctx.Err(); err != nil {
			return err
		}
		n.mu.Lock()
		whisper := p.inputWhisper
		ttsID := p.ttsID
		n.mu.Unlock()
		if !whisper {
			if cached := n.fastAudio.get(speech); cached != nil {
				if err := n.playCachedStaticTTS(p, cached); err == nil {
					if ttsID != "" {
						n.mu.Lock()
						delete(n.tts, ttsID)
						n.mu.Unlock()
					}
					return nil
				}
			} else if ttsID != "" {
				n.mu.Lock()
				p.fastAudioCaptureID = ttsID
				p.fastAudioCaptureText = speech
				p.fastAudioCaptureStream = 0
				p.fastAudioCaptureSpeak = nil
				p.fastAudioCapturePages = nil
				p.fastAudioCaptureBytes = 0
				n.mu.Unlock()
			}
		}
	}
	return n.synthesize(p, speech)
}

func (n *Native) playCachedStaticTTS(p *nativeRequest, cached *cachedStaticTTS) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil {
		n.mu.Unlock()
		return context.Canceled
	}
	streamID := nextSyntheticCueStreamID()
	speak := proto.Clone(cached.speak).(*server.TServerMessage)
	if ev := speak.GetEvent(); ev != nil && ev.Header != nil {
		ev.Header.RefMessageId = p.id
		ev.Header.StreamId = new(int64(streamID))
		if ref := ev.Header.SubRequestRef; ref != nil {
			ref.MessageId = p.id
			ref.RequestId = p.requestID
		}
	}
	if p.firstTTSAt.IsZero() {
		p.firstTTSAt = time.Now()
	}
	musicPlaying := p.musicPlaying
	n.mu.Unlock()

	speakBytes, err := (wire.Frame{Server: speak, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
		return err
	}
	var o oggSpeech
	o.leadInFrames = audioLeadInFrames(musicPlaying)
	o.next()
	var repacked []byte
	repackOK := true
	for _, pg := range cached.rawPages {
		out, feedErr := o.feed(pg)
		if feedErr != nil {
			repackOK = false
			break
		}
		repacked = append(repacked, out...)
	}
	if repackOK && o.endSource() == nil {
		repacked = append(repacked, o.finish()...)
	} else {
		repackOK = false
	}
	if repackOK && len(repacked) > 0 {
		if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, repacked)); err != nil {
			return err
		}
	} else {
		for _, pg := range cached.rawPages {
			if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, pg)); err != nil {
				return err
			}
		}
	}
	closeMsg := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: p.id, StreamId: int64(streamID),
		Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
	}}}
	closeBytes, err := (wire.Frame{Server: closeMsg, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, closeBytes); err != nil {
		return err
	}
	n.mu.Lock()
	if n.listenTurn == p {
		n.disarmListenLocked()
	}
	n.mu.Unlock()
	reply.Delivered(p.ctx)
	slog.Info("native_fastpath_audio_cache_hit", "request", p.reqTag(), "stream", streamID)
	return nil
}

func hasActionDirectives(directives []*directive.TDirective) bool {
	for _, d := range directives {
		if d.GetType() != "client_action" || d.GetName() != "tts_play_placeholder" {
			return true
		}
	}
	return false
}
func (p *nativeRequest) offline() bool { return p.speech != nil && p.speech.rule.Mode == VoiceOffline }
func (n *Native) synthesize(p *nativeRequest, text string) error {
	if p.offline() || n.voice.Offline() {
		return nil
	}
	if n.extensions != nil && p.spokenPrefix == "" && p.ttsID != p.progressTTS && !p.private {
		audio, err := n.extensions.Synthesize(p.ctx, text)
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if err == nil && len(audio) > 0 {
			if sent, sendErr := n.pluginSpeech(p, audio); sent {
				return sendErr
			}
		}
	}
	// Only synthesis needs the acoustic result. Routing (including the
	// Yandex pass-through), tools and text generation must not wait for it.
	n.waitWhisperReady(p)
	if err := p.ctx.Err(); err != nil {
		return err
	}
	n.mu.Lock()
	whisper := p.inputWhisper
	n.mu.Unlock()
	rawText := text
	if whisper {
		text = `<speaker is_whisper="true">` + text
		slog.Info("tts_whisper_enabled", "request", p.reqTag())
	}
	if strings.Contains(text, "<speaker") {
		n.mu.Lock()
		p.markedTTS = true
		n.mu.Unlock()
	}
	n.mu.Lock()
	ttsID := p.ttsID
	isProgress := ttsID == p.progressTTS
	n.mu.Unlock()
	t := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: ttsID}, Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{Text: new(text), Lang: new("ru-RU"), Format: new("audio/opus")}}}}}
	b, err := (wire.Frame{Client: t, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.upForTurn(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if !isProgress {
		n.armTTSWatchdog(p, ttsID, rawText, whisper)
	}
	return nil
}
func endsWithQuestion(text string) bool {
	trimmed := strings.TrimRight(text, " \t\r\n\"'»”’)]}")
	return strings.HasSuffix(trimmed, "?")
}

func requestTag(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:4])
}

// Quasar uses Yandex TGUID spelling (8-8-8-8), not RFC UUID spelling.
func newID() string {
	return sound.NewStreamID()
}

func (n *Native) makeContinue(p *nativeRequest) ([]byte, error) {
	h := proto.Clone(p.header).(*header.TEventHeader)
	h.MessageId = newID()
	h.RefMessageId = ""
	h.StreamId = nil
	m := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: h, Event: &client.TClientMessage_TEvent_ContinueRequest{ContinueRequest: &continuation.TContinueRequest{RequestMessageId: p.id}}}}}
	return (wire.Frame{Client: m, Prefix: []byte("AAPI")}).Marshal()
}

func (n *Native) ack(p *nativeRequest) error {
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_InputStartAck{InputStartAck: &ack.TInputStartAck{RequestStartTime: uint64(time.Now().UnixMilli())}}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.downForTurn(p.ctx, websocket.MessageBinary, b)
}

func canReplaceResponse(r *response.TAliceResponseProto) bool {
	for _, d := range r.GetResponse().GetDirectives() {
		if d.GetType() != "client_action" || d.GetName() != "tts_play_placeholder" {
			return false
		}
	}
	return true
}

func (n *Native) isRefusal(text string) bool {
	if detector, ok := n.resolver.(interface{ IsRefusal(string) bool }); ok {
		return detector.IsRefusal(text)
	}
	return IsRefusal(text)
}

func (n *Native) discardStale(p *nativeRequest) {
	n.mu.Lock()
	n.finishListening(p)
	p.canceled = true
	p.cancel()
	n.stopSpecLocked(p)
	n.takeCloudLocked(p, true)
	n.mu.Unlock()
	_ = n.sendCancel(n.ctx, p.id)
}

func extractAsrRecognition(asr *asrproto.TAsrResult) string {
	if len(asr.GetRecognition()) > 0 {
		r := asr.GetRecognition()[0]
		if norm := r.GetNormalized(); norm != "" {
			return norm
		}
		var words []string
		for _, w := range r.GetWords() {
			words = append(words, w.GetValue())
		}
		if len(words) > 0 {
			return strings.Join(words, " ")
		}
	}
	if agg := asr.GetAggregatedRecognition(); agg != nil {
		return agg.GetRecognizedText()
	}
	return ""
}

var incompleteSpecTailWords = map[string]bool{
	"и": true, "а": true, "но": true, "или": true, "что": true, "как": true,
	"в": true, "во": true, "на": true, "по": true, "о": true, "об": true,
	"от": true, "до": true, "для": true, "про": true, "при": true, "под": true,
	"над": true, "из": true, "за": true, "с": true, "со": true, "у": true, "к": true, "ко": true,
	"ну": true, "вот": true, "этот": true, "эта": true, "это": true, "эти": true,
	"если": true, "когда": true, "чтобы": true, "чтоб": true, "ли": true, "же": true, "бы": true,
	"который": true, "которая": true, "которое": true, "которые": true,
	"не": true, "ни": true, "уже": true, "еще": true, "очень": true, "просто": true, "типа": true, "короче": true,
	"кто": true, "такой": true, "такая": true, "такое": true, "такие": true,
	"какой": true, "какая": true, "какое": true, "какие": true,
	"сколько": true, "где": true, "куда": true, "почему": true, "зачем": true,
	"расскажи": true, "объясни": true, "скажи": true, "подскажи": true, "найди": true, "проверь": true,
	"можно": true, "нужно": true, "надо": true,
}

var trailingImperativeSpecWords = map[string]bool{
	"расскажи": true,
	"скажи":    true,
	"объясни":  true,
}

// isIncompleteSpecTail blocks dangling sentence fragments while allowing
// complete Russian questions that finish with a trailing imperative
// (e.g. "...в каких они были нарядах расскажи").
func isIncompleteSpecTail(fields []string) bool {
	if len(fields) == 0 {
		return true
	}
	last := fields[len(fields)-1]
	if len(fields) >= 4 && trailingImperativeSpecWords[last] {
		return false
	}
	return incompleteSpecTailWords[last]
}

func normalizeSpecText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "ё", "е")
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		} else {
			space = true
		}
	}
	res := b.String()
	// Strip leading wakeword prefixes so partials match normalized finals.
	for _, prefix := range []string{
		"слушай алиса ", "привет алиса ", "окей алиса ", "эй алиса ", "алиса ",
		"слушай яндекс ", "привет яндекс ", "окей яндекс ", "эй яндекс ", "яндекс ",
	} {
		if strings.HasPrefix(res, prefix) {
			res = strings.TrimPrefix(res, prefix)
			break
		}
	}
	return res
}

var specEdgeFillers = map[string]bool{
	"ну": true, "эм": true, "мм": true, "ээ": true, "э": true,
	"вот": true, "пожалуйста": true, "плиз": true,
}

var specOrdinalSingle = map[string]string{
	"первого": "1", "первое": "1",
	"второго": "2", "второе": "2",
	"третьего": "3", "третье": "3",
	"четвертого": "4", "четвертое": "4",
	"пятого": "5", "пятое": "5",
	"шестого": "6", "шестое": "6",
	"седьмого": "7", "седьмое": "7",
	"восьмого": "8", "восьмое": "8",
	"девятого": "9", "девятое": "9",
	"десятого": "10", "десятое": "10",
	"одиннадцатого": "11", "одиннадцатое": "11",
	"двенадцатого": "12", "двенадцатое": "12",
	"тринадцатого": "13", "тринадцатое": "13",
	"четырнадцатого": "14", "четырнадцатое": "14",
	"пятнадцатого": "15", "пятнадцатое": "15",
	"шестнадцатого": "16", "шестнадцатое": "16",
	"семнадцатого": "17", "семнадцатое": "17",
	"восемнадцатого": "18", "восемнадцатое": "18",
	"девятнадцатого": "19", "девятнадцатое": "19",
	"двадцатого": "20", "двадцатое": "20",
	"тридцатого": "30", "тридцатое": "30",
}

var specOrdinalUnits = map[string]string{
	"первого": "1", "первое": "1",
	"второго": "2", "второе": "2",
	"третьего": "3", "третье": "3",
	"четвертого": "4", "четвертое": "4",
	"пятого": "5", "пятое": "5",
	"шестого": "6", "шестое": "6",
	"седьмого": "7", "седьмое": "7",
	"восьмого": "8", "восьмое": "8",
	"девятого": "9", "девятое": "9",
}

var specBrandBigrams = map[string]string{
	"вай фай":        "wifi",
	"wi fi":          "wifi",
	"чат жпт":        "chatgpt",
	"чат гпт":        "chatgpt",
	"чат джипити":    "chatgpt",
	"chat gpt":       "chatgpt",
	"эппл мьюзик":    "applemusic",
	"apple music":    "applemusic",
	"ю туб":          "youtube",
	"тик ток":        "tiktok",
	"tik tok":        "tiktok",
	"апп стор":       "appstore",
	"app store":      "appstore",
	"гугл плей":      "googleplay",
	"google play":    "googleplay",
	"эйр плей":       "airplay",
	"аир плей":       "airplay",
	"air play":       "airplay",
	"хоум ассистант": "homeassistant",
	"home assistant": "homeassistant",
	"мак бук":        "macbook",
	"mac book":       "macbook",
	"ай пад":         "ipad",
	"ай фон":         "iphone",
	"плей стейшн":    "playstation",
	"play station":   "playstation",
	"скай лейк":      "skylake",
	"sky lake":       "skylake",
}

var specBrandTokens = map[string]string{
	"айфон":       "iphone",
	"айпад":       "ipad",
	"макбук":      "macbook",
	"вайфай":      "wifi",
	"блютуз":      "bluetooth",
	"блютус":      "bluetooth",
	"ютуб":        "youtube",
	"ютьюб":       "youtube",
	"чатжпт":      "chatgpt",
	"чатгпт":      "chatgpt",
	"чатджипити":  "chatgpt",
	"жпт":         "gpt",
	"гпт":         "gpt",
	"джипити":     "gpt",
	"телеграм":    "telegram",
	"телеграмм":   "telegram",
	"ватсап":      "whatsapp",
	"вотсап":      "whatsapp",
	"ватсапп":     "whatsapp",
	"гугл":        "google",
	"эппл":        "apple",
	"эпл":         "apple",
	"самсунг":     "samsung",
	"сяоми":       "xiaomi",
	"ксяоми":      "xiaomi",
	"спотифай":    "spotify",
	"тикток":      "tiktok",
	"инстаграм":   "instagram",
	"инстаграмм":  "instagram",
	"дискорд":     "discord",
	"нетфликс":    "netflix",
	"стим":        "steam",
	"винда":       "windows",
	"виндовс":     "windows",
	"линукс":      "linux",
	"андроид":     "android",
	"питон":       "python",
	"джава":       "java",
	"докер":       "docker",
	"гитхаб":      "github",
	"биткоин":     "bitcoin",
	"биткойн":     "bitcoin",
	"эфириум":     "ethereum",
	"тесла":       "tesla",
	"озон":        "ozon",
	"вайлдберриз": "wildberries",
	"валберис":    "wildberries",
	"алиэкспресс": "aliexpress",
	"эйрподс":     "airpods",
	"эйрплей":     "airplay",
	"аирплей":     "airplay",
	"джимини":     "gemini",
	"джемини":     "gemini",
	"клод":        "claude",
	"дипсик":      "deepseek",
	"опенаи":      "openai",
	"натура":      "natura",
	"датсун":      "datsun",
	// Unit plural normalization so ITN symbols match singular/genitive spoken forms.
	"процент":  "процентов",
	"процента": "процентов",
	"рубль":    "рублей",
	"рубля":    "рублей",
	"доллар":   "долларов",
	"доллара":  "долларов",
	"градус":   "градусов",
	"градуса":  "градусов",
}

func expandSpecITNSymbols(s string) string {
	if !strings.ContainsAny(s, "+%₽$€°-−") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	var prev rune
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		next := i + size
		switch r {
		case '+':
			b.WriteString(" плюс ")
		case '%':
			b.WriteString(" процентов ")
		case '₽':
			b.WriteString(" рублей ")
		case '$':
			b.WriteString(" долларов ")
		case '€':
			b.WriteString(" евро ")
		case '°':
			b.WriteString(" градусов ")
		case '-', '−':
			unaryPrev := i == 0 || unicode.IsSpace(prev) || prev == '(' || prev == '[' || prev == ',' || prev == ':' || prev == ';'
			nextDigit := false
			if next < len(s) {
				nr, _ := utf8.DecodeRuneInString(s[next:])
				nextDigit = nr >= '0' && nr <= '9'
			}
			if unaryPrev && nextDigit {
				b.WriteString(" минус ")
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
		prev = r
		i = next
	}
	return b.String()
}

// canonicalSpecKey expands ITN symbols before stripping punctuation, folds
// Russian ordinal dates (1..31), spoken numbers, and common Cyrillic<->Latin
// tech/brand pairs, and strips edge hesitation/courtesy fillers (never
// negations or content words) so Yandex final ITN matches speculative runs.
func canonicalSpecKey(s string) string {
	return canonicalSpecKeyFromNorm(normalizeSpecText(expandSpecITNSymbols(s)))
}

func canonicalSpecKeyFromNorm(norm string) string {
	if norm == "" {
		return ""
	}
	rawFields := strings.Fields(norm)
	// Fold Russian ordinal dates 1..31 before cardinal spoken-number folding.
	ordFields := make([]string, 0, len(rawFields))
	for i := 0; i < len(rawFields); i++ {
		w := rawFields[i]
		if w == "двадцать" && i+1 < len(rawFields) {
			if u, ok := specOrdinalUnits[rawFields[i+1]]; ok {
				ordFields = append(ordFields, "2"+u)
				i++
				continue
			}
		} else if w == "тридцать" && i+1 < len(rawFields) {
			if rawFields[i+1] == "первого" || rawFields[i+1] == "первое" {
				ordFields = append(ordFields, "31")
				i++
				continue
			}
		} else if d, ok := specOrdinalSingle[w]; ok {
			ordFields = append(ordFields, d)
			continue
		}
		ordFields = append(ordFields, w)
	}
	folded := normalizeSpokenNumbers(strings.Join(ordFields, " "))
	fields := strings.Fields(folded)
	// Fold common Cyrillic<->Latin tech/brand bigrams and tokens.
	brandFields := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		if i+1 < len(fields) {
			if repl, ok := specBrandBigrams[fields[i]+" "+fields[i+1]]; ok {
				brandFields = append(brandFields, repl)
				i++
				continue
			}
		}
		if repl, ok := specBrandTokens[fields[i]]; ok {
			brandFields = append(brandFields, repl)
			continue
		}
		brandFields = append(brandFields, fields[i])
	}
	start, end := 0, len(brandFields)
	for start < end && specEdgeFillers[brandFields[start]] {
		start++
	}
	for end > start && specEdgeFillers[brandFields[end-1]] {
		end--
	}
	if start >= end {
		return strings.Join(brandFields, " ")
	}
	return strings.Join(brandFields[start:end], " ")
}

func collapseRepeatedLetters(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var prev rune
	for _, r := range s {
		if unicode.IsLetter(r) && r == prev {
			continue
		}
		b.WriteRune(r)
		prev = r
	}
	return b.String()
}

const defaultSpecFlickerGrace = 150 * time.Millisecond

var specMidFillers = map[string]bool{
	"ну":  true,
	"вот": true,
	"же":  true,
	"а":   true,
	"да":  true,
}

var specInterrogativeWords = map[string]string{
	"кто": "кто", "кого": "кто", "кому": "кто", "кем": "кто",
	"что": "что", "чего": "что", "чему": "что", "чем": "что",
	"где": "где", "куда": "куда", "откуда": "откуда",
	"когда": "когда", "почему": "почему", "зачем": "зачем",
	"сколько": "сколько", "почем": "сколько",
	"как": "как",
	"какой": "какой", "какая": "какой", "какое": "какой", "какие": "какой", "каких": "какой",
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func sameSpecDigits(a, b string) bool {
	var da, db []rune
	for _, r := range a {
		if unicode.IsDigit(r) {
			da = append(da, r)
		}
	}
	for _, r := range b {
		if unicode.IsDigit(r) {
			db = append(db, r)
		}
	}
	return slices.Equal(da, db)
}

func sameSpecNegation(a, b string) bool {
	countNeg := func(s string) (ne, net, ni, bez int) {
		for w := range strings.FieldsSeq(s) {
			switch w {
			case "не":
				ne++
			case "нет":
				net++
			case "ни":
				ni++
			case "без":
				bez++
			}
		}
		return
	}
	a1, a2, a3, a4 := countNeg(a)
	b1, b2, b3, b4 := countNeg(b)
	return a1 == b1 && a2 == b2 && a3 == b3 && a4 == b4
}

func sameSpecInterrogatives(a, b string) bool {
	collect := func(s string) []string {
		var out []string
		for w := range strings.FieldsSeq(s) {
			if stem, ok := specInterrogativeWords[w]; ok {
				out = append(out, stem)
			}
		}
		return out
	}
	return slices.Equal(collect(a), collect(b))
}

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') {
			return true
		}
	}
	return false
}

// translitLatinToCyrillic maps Latin brand tokens to simple Russian phonetic
// equivalents so Yandex ASR Cyrillic<->Latin rescoring drift (e.g. "natura"
// vs "натура", "datsun" vs "дацан") matches without false-matching unrelated words.
func translitLatinToCyrillic(s string) string {
	if !hasASCIILetter(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := 0; i < len(s); {
		c := s[i]
		if c < 'a' || c > 'z' {
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += size
			continue
		}
		rest := s[i:]
		switch {
		case strings.HasPrefix(rest, "shch"):
			b.WriteString("щ")
			i += 4
			continue
		case strings.HasPrefix(rest, "sch"):
			b.WriteString("ш")
			i += 3
			continue
		case strings.HasPrefix(rest, "sh"):
			b.WriteString("ш")
			i += 2
			continue
		case strings.HasPrefix(rest, "ch"):
			b.WriteString("ч")
			i += 2
			continue
		case strings.HasPrefix(rest, "zh"):
			b.WriteString("ж")
			i += 2
			continue
		case strings.HasPrefix(rest, "kh"):
			b.WriteString("х")
			i += 2
			continue
		case strings.HasPrefix(rest, "ts"):
			b.WriteString("ц")
			i += 2
			continue
		case strings.HasPrefix(rest, "ph"):
			b.WriteString("ф")
			i += 2
			continue
		case strings.HasPrefix(rest, "th"):
			b.WriteString("т")
			i += 2
			continue
		case strings.HasPrefix(rest, "ck"):
			b.WriteString("к")
			i += 2
			continue
		case strings.HasPrefix(rest, "qu"):
			b.WriteString("кв")
			i += 2
			continue
		case strings.HasPrefix(rest, "oo"):
			b.WriteString("у")
			i += 2
			continue
		case strings.HasPrefix(rest, "ee"), strings.HasPrefix(rest, "ea"):
			b.WriteString("и")
			i += 2
			continue
		case strings.HasPrefix(rest, "ai"), strings.HasPrefix(rest, "ay"):
			b.WriteString("ай")
			i += 2
			continue
		case strings.HasPrefix(rest, "ei"), strings.HasPrefix(rest, "ey"):
			b.WriteString("ей")
			i += 2
			continue
		case strings.HasPrefix(rest, "oi"), strings.HasPrefix(rest, "oy"):
			b.WriteString("ой")
			i += 2
			continue
		case strings.HasPrefix(rest, "ou"):
			b.WriteString("ау")
			i += 2
			continue
		case strings.HasPrefix(rest, "ya"):
			b.WriteString("я")
			i += 2
			continue
		case strings.HasPrefix(rest, "yu"):
			b.WriteString("ю")
			i += 2
			continue
		case strings.HasPrefix(rest, "yo"):
			b.WriteString("е")
			i += 2
			continue
		}
		switch c {
		case 'a':
			b.WriteString("а")
		case 'b':
			b.WriteString("б")
		case 'c':
			if i+1 < len(s) && (s[i+1] == 'e' || s[i+1] == 'i' || s[i+1] == 'y') {
				b.WriteString("с")
			} else {
				b.WriteString("к")
			}
		case 'd':
			b.WriteString("д")
		case 'e':
			b.WriteString("е")
		case 'f':
			b.WriteString("ф")
		case 'g':
			b.WriteString("г")
		case 'h':
			b.WriteString("х")
		case 'i', 'y':
			b.WriteString("и")
		case 'j':
			b.WriteString("дж")
		case 'k', 'q':
			b.WriteString("к")
		case 'l':
			b.WriteString("л")
		case 'm':
			b.WriteString("м")
		case 'n':
			b.WriteString("н")
		case 'o':
			b.WriteString("о")
		case 'p':
			b.WriteString("п")
		case 'r':
			b.WriteString("р")
		case 's':
			b.WriteString("с")
		case 't':
			b.WriteString("т")
		case 'u':
			b.WriteString("у")
		case 'v', 'w':
			b.WriteString("в")
		case 'x':
			b.WriteString("кс")
		case 'z':
			b.WriteString("з")
		}
		i++
	}
	return b.String()
}

func tokenMultisetJaccard(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	counts := make(map[string]int, len(a))
	for _, w := range a {
		counts[w]++
	}
	inter := 0
	for _, w := range b {
		if counts[w] > 0 {
			counts[w]--
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func stripSpecMidFillers(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, w := range tokens {
		if !specMidFillers[w] {
			out = append(out, w)
		}
	}
	return out
}

func levenshteinBounded(a, b []rune, limit int) int {
	if absInt(len(a)-len(b)) > limit {
		return limit + 1
	}
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > limit {
			return limit + 1
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func specCanonMatch(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	// Hard semantic invariants: never fuzzy-match across different numbers,
	// negation polarity, or interrogative words.
	if !sameSpecDigits(a, b) || !sameSpecNegation(a, b) || !sameSpecInterrogatives(a, b) {
		return false
	}
	ta := translitLatinToCyrillic(a)
	tb := translitLatinToCyrillic(b)
	if ta == tb {
		return true
	}
	ca := strings.ReplaceAll(ta, " ", "")
	cb := strings.ReplaceAll(tb, " ", "")
	if ca == cb && utf8.RuneCountInString(ca) >= 4 {
		return true
	}
	da := collapseRepeatedLetters(ca)
	db := collapseRepeatedLetters(cb)
	if da == db && utf8.RuneCountInString(da) >= 4 {
		return true
	}
	// Ignore harmless mid/edge filler particles (ну, вот, же, а, да) only when
	// token Jaccard >= 0.85 and remaining content tokens match.
	fa := strings.Fields(ta)
	fb := strings.Fields(tb)
	if tokenMultisetJaccard(fa, fb) >= 0.85 {
		sa := stripSpecMidFillers(fa)
		sb := stripSpecMidFillers(fb)
		if len(sa) > 0 && len(sb) > 0 {
			ja := strings.Join(sa, " ")
			jb := strings.Join(sb, " ")
			if ja == jb {
				return true
			}
			sca := strings.ReplaceAll(ja, " ", "")
			scb := strings.ReplaceAll(jb, " ", "")
			if sca == scb && utf8.RuneCountInString(sca) >= 4 {
				return true
			}
			if collapseRepeatedLetters(sca) == collapseRepeatedLetters(scb) && utf8.RuneCountInString(collapseRepeatedLetters(sca)) >= 4 {
				return true
			}
		}
	}
	// Bounded fuzzy tolerance for Yandex final ASR rescoring drift:
	// allow <=2 rune edit distance on >=12-rune transcripts.
	ra := []rune(ta)
	rb := []rune(tb)
	if len(ra) >= 12 && len(rb) >= 12 && levenshteinBounded(ra, rb, 2) <= 2 {
		return true
	}
	return false
}

// handleSpeculativePartialLocked inspects non-final AsrResult frames under n.mu.
// Launches speculative LLM immediately when Yandex marks AggregatedRecognition.IsFinal=true
// or when an identical complete partial repeats, OR after a short idle-stability timer
// (default 180ms, 140ms for >=3 words) while Yandex EPD waits in silence before EndOfUtt.
func (n *Native) handleSpeculativePartialLocked(p *nativeRequest, asr *asrproto.TAsrResult) {
	if p.started || p.canceled || p.local || p.cloud {
		return
	}
	cand := strings.TrimSpace(extractAsrRecognition(asr))
	norm := normalizeSpecText(cand)
	canon := canonicalSpecKey(cand)
	agg := asr.GetAggregatedRecognition()
	aggFinal := agg != nil && agg.GetIsFinal()
	if p.spec != nil {
		wsMatch := !n.smartWebSearchEnabled() || (skipWebSearchForSmartMode(cand, nil) == skipWebSearchForSmartMode(p.spec.text, nil))
		if norm == "" || norm == p.spec.norm || (specCanonMatch(canon, p.spec.canonical) && wsMatch) {
			if p.specCancelGraceCancel != nil {
				p.specCancelGraceCancel()
				p.specCancelGraceCancel = nil
			}
			return
		}
		// Short grace debounce before cancelling an already-running p.spec on
		// transient mid-utterance shorter/prefix partial flicker.
		isFlicker := !aggFinal && (strings.HasPrefix(p.spec.norm, norm) || utf8.RuneCountInString(norm) < utf8.RuneCountInString(p.spec.norm))
		if isFlicker {
			p.specFlickerCand = cand
			p.specFlickerNorm = norm
			p.specFlickerCanon = canon
			if p.specCancelGraceCancel != nil {
				return
			}
			grace := n.specFlickerGrace
			if grace <= 0 {
				grace = defaultSpecFlickerGrace
			}
			activeSpec := p.spec
			gctx, gcancel := context.WithCancel(p.ctx)
			p.specCancelGraceCancel = gcancel
			n.wg.Go(func() {
				timer := time.NewTimer(grace)
				defer timer.Stop()
				select {
				case <-gctx.Done():
					return
				case <-timer.C:
				}
				n.mu.Lock()
				if p.started || p.canceled || p.local || p.cloud || p.spec != activeSpec || p.specCancelGraceCancel == nil {
					n.mu.Unlock()
					return
				}
				p.specCancelGraceCancel = nil
				n.cleanupSpecPreTTSLocked(p.spec)
				p.spec.abort()
				p.spec = nil
				fc, fn, fcanon := p.specFlickerCand, p.specFlickerNorm, p.specFlickerCanon
				n.armSpeculativeCandidateLocked(p, fc, fn, fcanon, false)
				n.mu.Unlock()
			})
			return
		}
		if p.specCancelGraceCancel != nil {
			p.specCancelGraceCancel()
			p.specCancelGraceCancel = nil
		}
		n.cleanupSpecPreTTSLocked(p.spec)
		p.spec.abort()
		p.spec = nil
	}
	n.armSpeculativeCandidateLocked(p, cand, norm, canon, aggFinal)
}

func (n *Native) armSpeculativeCandidateLocked(p *nativeRequest, cand, norm, canon string, aggFinal bool) {
	if p.specTimerCancel != nil {
		p.specTimerCancel()
		p.specTimerCancel = nil
	}
	if !aggFinal && p.specAttempts >= 4 {
		return
	}
	fields := strings.Fields(norm)
	if aggFinal {
		if len(fields) == 0 || utf8.RuneCountInString(norm) < 4 {
			p.specCandidate = norm
			p.specPartialN = 0
			return
		}
		p.specCandidate = norm
		n.wg.Go(func() { n.tryLaunchSpeculative(p, cand, norm, canon, true) })
		return
	}
	singleWordFastPath := false
	if !fastpath.IsBareWake(cand) && len(fields) == 1 && utf8.RuneCountInString(norm) >= 4 {
		if fp, ok := n.resolver.(interface{ PreviewFastPath(string) (string, bool) }); ok {
			if _, matched := fp.PreviewFastPath(cand); matched {
				singleWordFastPath = true
			}
		}
	}
	if !singleWordFastPath && (len(fields) < 2 || utf8.RuneCountInString(norm) < 8) {
		p.specCandidate = norm
		p.specPartialN = 0
		return
	}
	if isIncompleteSpecTail(fields) {
		p.specCandidate = norm
		p.specPartialN = 0
		return
	}
	if norm == p.specCandidate && p.specPartialN >= 1 {
		p.specPartialN++
		n.wg.Go(func() { n.tryLaunchSpeculative(p, cand, norm, canon, false) })
		return
	}
	p.specCandidate = norm
	p.specPartialN = 1
	idleDelay := n.SpeculativeIdleDelay
	if idleDelay <= 0 {
		idleDelay = 180 * time.Millisecond
		if singleWordFastPath {
			idleDelay = 80 * time.Millisecond
		} else if len(fields) >= 3 {
			idleDelay = 140 * time.Millisecond
		}
	}
	tctx, tcancel := context.WithCancel(p.ctx)
	p.specTimerCancel = tcancel
	n.wg.Go(func() {
		timer := time.NewTimer(idleDelay)
		defer timer.Stop()
		select {
		case <-tctx.Done():
			return
		case <-timer.C:
		}
		n.tryLaunchSpeculative(p, cand, norm, canon, false)
	})
}

func (n *Native) startSpecPreTTS(p *nativeRequest, spec *speculativeRun, rawChunk string) bool {
	chunk := strings.TrimSpace(speechText(rawChunk))
	if chunk == "" || strings.Contains(chunk, "<speaker") {
		return false
	}
	// Reserve spec.preTTSID synchronously so instant AnswerCache/FastPath hits
	// cannot race spec.done before promoteSpecPreTTS sees preTTSID.
	n.mu.Lock()
	if p.started || p.canceled || p.spec != spec || spec.aborted.Load() || spec.preTTSID != "" || p.ctx.Err() != nil {
		n.mu.Unlock()
		return false
	}
	preID := newID()
	spec.preTTSID = preID
	spec.preTTSText = chunk
	n.tts[preID] = p
	whisper := p.inputWhisper
	var ws *whisperStream
	var audioSnap []byte
	if n.autoWhisperEnabled() {
		if p.whisperStream != nil {
			ws = p.whisperStream
		} else if len(p.audioInput) > 0 {
			audioSnap = append([]byte(nil), p.audioInput...)
		}
	}
	n.mu.Unlock()

	n.wg.Go(func() {
		w := whisper
		checked := false
		suppressed := ""
		usedTail := false
		var snap whisperMetrics
		var snapDiag whisperDiag
		if ws != nil {
			if m, d, ok := ws.SnapshotMetricsWithDiag(); ok {
				snap, usedTail = selectWhisperMetrics(m, d)
				snapDiag = d
				w, suppressed = effectiveWhisper(snap)
				// Re-check at EndOfUtt if mid-utterance snapshot lacked trailing EPD silence.
				checked = !snap.LowContrast && suppressed != "low_contrast" && suppressed != "stationary_noise"
			}
		} else if len(audioSnap) > 0 {
			if pcm, err := decodeWhisperOpus(audioSnap); err == nil {
				snap = acousticWhisper(pcm)
				snapDiag.PCMMS = len(pcm) * 1000 / 16000
				w, suppressed = effectiveWhisper(snap)
				checked = !snap.LowContrast && suppressed != "low_contrast" && suppressed != "stationary_noise"
			}
		}
		if checked {
			n.mu.Lock()
			spec.whisperChecked = true
			spec.whisper = w
			spec.whisperSnapPCMMS = snapDiag.PCMMS
			spec.whisperSnapActive = snap.Active
			spec.whisperSnapFrames = snapDiag.Frames
			n.mu.Unlock()
		}
		if spec.aborted.Load() || p.ctx.Err() != nil {
			n.mu.Lock()
			if spec.preTTSID == preID && !spec.preTTSUsed {
				delete(n.tts, preID)
				spec.preTTSID = ""
				spec.preTTSText = ""
			}
			n.mu.Unlock()
			return
		}
		slog.Info("native_speculative_pre_tts", "request", p.reqTag(), "chunk_bytes", len(chunk), "whisper", w, "raw_whisper", snap.Whisper, "low_contrast", snap.LowContrast, "suppressed", suppressed, "used_tail", usedTail, "snr_db", math.Round(snap.SNRDB*10)/10, "checked", checked, "active_frames", snap.Active, "voiced_run", snap.MaxVoicedRun, "r1", math.Round(snap.MedianR1*1000)/1000, "zcr", snap.ZCR, "periodicity", snap.Periodicity, "voiced_fraction", snap.Voiced, "pcm_ms", snapDiag.PCMMS, "streams", snapDiag.Streams)
		if err := n.sendTtsGenerate(spec.ctx, preID, chunk, w); err != nil {
			n.mu.Lock()
			used := spec.preTTSUsed
			ready := p.streamReady
			cleared := false
			if spec.preTTSID == preID && !used {
				delete(n.tts, preID)
				spec.preTTSID = ""
				spec.preTTSText = ""
				cleared = true
			}
			n.mu.Unlock()
			if used {
				if ready != nil {
					select {
					case <-ready:
					case <-p.ctx.Done():
					}
				}
				n.abortOpenStream(p)
				p.cancel()
			} else if cleared && !spec.aborted.Load() && p.ctx.Err() == nil {
				spec.requeueOrDispatchPreChunks([]string{chunk})
			}
		}
	})
	return true
}

// maybeLaunchSpecPreTTSNext pipelines chunk 2 TTS during EPD silence once chunk 1's
// pre-TTS has closed, eliminating mid-sentence WAN TTS gaps on speculative hits.
func (n *Native) maybeLaunchSpecPreTTSNext(p *nativeRequest, spec *speculativeRun) {
	if spec == nil {
		return
	}
	n.mu.Lock()
	eligible := !p.started && !p.canceled && p.spec == spec && !spec.aborted.Load() &&
		spec.preTTSID != "" && spec.preTTSClosed && !spec.preTTSUsed &&
		spec.preNextTTSID == "" && p.ctx.Err() == nil
	n.mu.Unlock()
	if !eligible {
		return
	}
	chunks := spec.takePreChunks()
	if len(chunks) == 0 {
		return
	}
	merged := strings.TrimSpace(speechText(strings.Join(chunks, " ")))
	if merged == "" || strings.Contains(merged, "<speaker") {
		return
	}
	n.mu.Lock()
	if p.started || p.canceled || p.spec != spec || spec.aborted.Load() ||
		spec.preTTSID == "" || !spec.preTTSClosed || spec.preTTSUsed ||
		spec.preNextTTSID != "" || p.ctx.Err() != nil {
		n.mu.Unlock()
		if !p.canceled && !spec.aborted.Load() && p.ctx.Err() == nil {
			spec.requeueOrDispatchPreChunks(chunks)
		}
		return
	}
	preNextID := newID()
	spec.preNextTTSID = preNextID
	spec.preNextTTSText = merged
	n.tts[preNextID] = p
	w := spec.whisper
	n.mu.Unlock()

	n.wg.Go(func() {
		if spec.aborted.Load() || p.ctx.Err() != nil {
			n.mu.Lock()
			if spec.preNextTTSID == preNextID {
				delete(n.tts, preNextID)
				if spec.preNextTTSStream != 0 {
					delete(n.streams, spec.preNextTTSStream)
				}
				spec.preNextTTSID = ""
				spec.preNextTTSText = ""
				spec.preNextTTSStream = 0
				spec.preNextTTSBuf = nil
				spec.preNextTTSBytes = 0
				spec.preNextTTSReady = false
				spec.preNextTTSClosed = false
			}
			n.mu.Unlock()
			return
		}
		slog.Info("native_speculative_pre_tts_next", "request", p.reqTag(), "chunk_bytes", len(merged), "whisper", w)
		if err := n.sendTtsGenerate(spec.ctx, preNextID, merged, w); err != nil {
			n.mu.Lock()
			if spec.preNextTTSID == preNextID {
				delete(n.tts, preNextID)
				if spec.preNextTTSStream != 0 {
					delete(n.streams, spec.preNextTTSStream)
				}
				spec.preNextTTSID = ""
				spec.preNextTTSText = ""
				spec.preNextTTSStream = 0
				spec.preNextTTSBuf = nil
				spec.preNextTTSBytes = 0
				spec.preNextTTSReady = false
				spec.preNextTTSClosed = false
			}
			n.mu.Unlock()
		}
	})
}

// promoteSpecPreTTS transitions a pre-synthesized (in-flight or buffered) speculative
// TTS stream into the confirmed live turn right after EndOfUtt for near-0ms first audio.
// Keeps p.spec intact while sendDeferredStart+deferredPart run and atomically flips
// preTTSUsed, transfers preNextTTS* -> nextTTS*, and clears p.spec under serverMu+mu.
func (n *Native) promoteSpecPreTTS(p *nativeRequest, spec *speculativeRun, specDone bool) bool {
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || spec.preTTSID == "" || spec.preTTSUsed {
		if p.spec == spec {
			p.spec = nil
		}
		n.mu.Unlock()
		return false
	}
	p.local = true
	p.streaming = true
	p.earlyStream = true
	p.listenOnStreamStart = true
	p.responseID = newID()
	ready := make(chan struct{})
	p.streamReady = ready
	gated := p.gated
	n.mu.Unlock()

	if gated {
		// Fire WAN sendCancel concurrently so loopback deferredStart + buffered audio
		// flush to 127.0.0.1 with zero WAN write serialization.
		n.wg.Go(func() {
			if err := n.sendCancel(p.ctx, p.id); err != nil {
				p.cancel()
			}
		})
	} else {
		if n.ack(p) != nil {
			close(ready)
			n.mu.Lock()
			n.cleanupSpecPreTTSLocked(spec)
			if p.spec == spec {
				p.spec = nil
			}
			n.mu.Unlock()
			p.cancel()
			return false
		}
	}
	if n.sendDeferredStart(p) != nil {
		close(ready)
		n.mu.Lock()
		n.cleanupSpecPreTTSLocked(spec)
		if p.spec == spec {
			p.spec = nil
		}
		n.mu.Unlock()
		p.cancel()
		return false
	}
	if n.deferredPart(p, "", "", false) != nil {
		close(ready)
		n.mu.Lock()
		n.cleanupSpecPreTTSLocked(spec)
		if p.spec == spec {
			p.spec = nil
		}
		n.mu.Unlock()
		n.abortOpenStream(p)
		p.cancel()
		return false
	}
	close(ready)
	n.keepaliveEarlyStream(p)

	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || spec.preTTSID == "" || spec.preTTSUsed {
		if p.spec == spec {
			p.spec = nil
		}
		n.mu.Unlock()
		n.abortOpenStream(p)
		p.cancel()
		return false
	}
	preID := spec.preTTSID
	preText := spec.preTTSText
	spec.preTTSUsed = true
	p.ttsID = preID
	p.ttsInFlight = true
	if spec.preNextTTSID != "" && p.nextTTSID == "" {
		// Hand off in-flight or buffered speculative chunk 2 atomically under serverMu+mu.
		p.nextTTSID = spec.preNextTTSID
		p.nextTTSText = spec.preNextTTSText
		p.nextTTSStream = spec.preNextTTSStream
		p.nextTTSBuf = spec.preNextTTSBuf
		p.nextTTSBytes = spec.preNextTTSBytes
		p.nextTTSReady = spec.preNextTTSReady
		p.nextTTSClosed = spec.preNextTTSClosed
		spec.preNextTTSID = ""
		spec.preNextTTSText = ""
		spec.preNextTTSStream = 0
		spec.preNextTTSBuf = nil
		spec.preNextTTSBytes = 0
		spec.preNextTTSReady = false
		spec.preNextTTSClosed = false
	}
	if p.spec == spec {
		p.spec = nil
	}
	whisper := p.inputWhisper
	speak := spec.preTTSSpeak
	wantFastCapture := spec.decision.Route == "fastpath" && !whisper && n.fastAudio != nil && isStaticFastPathPhrase(preText)
	if speak == nil {
		if wantFastCapture {
			p.fastAudioCaptureID = preID
			p.fastAudioCaptureText = preText
			p.fastAudioCaptureStream = 0
			p.fastAudioCaptureSpeak = nil
			p.fastAudioCapturePages = nil
			p.fastAudioCaptureBytes = 0
		}
		// Pre-TTS is still in flight upstream; serverFrame will deliver it directly.
		n.mu.Unlock()
		n.armTTSWatchdog(p, preID, preText, whisper)
		return true
	}
	p.ttsSpeakID = preID
	streamID := spec.preTTSStream
	buf := spec.preTTSBuf
	closed := spec.preTTSClosed
	spec.preTTSSpeak = nil
	spec.preTTSBuf = nil
	spec.preTTSBytes = 0
	if wantFastCapture {
		if closed && len(buf) > 0 {
			n.fastAudio.put(preText, speak, buf)
		} else if !closed {
			p.fastAudioCaptureID = preID
			p.fastAudioCaptureText = preText
			p.fastAudioCaptureStream = streamID
			p.fastAudioCaptureSpeak = proto.Clone(speak).(*server.TServerMessage)
			p.fastAudioCapturePages = make([][]byte, 0, len(buf))
			p.fastAudioCaptureBytes = 0
			for _, pg := range buf {
				if p.fastAudioCaptureBytes+len(pg) > maxFastAudioEntryBytes {
					break
				}
				cp := make([]byte, len(pg))
				copy(cp, pg)
				p.fastAudioCapturePages = append(p.fastAudioCapturePages, cp)
				p.fastAudioCaptureBytes += len(cp)
			}
		}
	}

	var nextID, nextText string
	var nextReady, nextClosed bool
	var nextBuf [][]byte
	if closed && p.nextTTSID != "" {
		nextID = p.nextTTSID
		nextText = p.nextTTSText
		nextReady = p.nextTTSReady
		nextClosed = p.nextTTSClosed
		nextBuf = p.nextTTSBuf
		p.nextTTSID = ""
		p.nextTTSText = ""
		p.nextTTSStream = 0
		p.nextTTSBuf = nil
		p.nextTTSBytes = 0
		p.nextTTSReady = false
		p.nextTTSClosed = false
	}

	speak.GetEvent().Header.RefMessageId = p.id
	if ref := speak.GetEvent().Header.SubRequestRef; ref != nil {
		ref.MessageId = p.id
		ref.RequestId = p.requestID
	}
	speakBytes, err := (wire.Frame{Server: speak, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		n.mu.Unlock()
		return false
	}
	p.audioStream = streamID
	p.audioStarted = true
	now := time.Now()
	if p.firstTTSAt.IsZero() {
		p.firstTTSAt = now
	}
	if p.audioOpenedAt.IsZero() {
		p.audioOpenedAt = now
	}
	singleShotComplete := closed && (nextID == "" || nextClosed) &&
		specDone && spec.err == nil && spec.result.Route != "yandex" && !spec.hasPendingText()
	musicPlaying := p.musicPlaying
	n.mu.Unlock()

	// p.audio is exclusively owned by n.serverMu; perform Ogg repacking outside n.mu.
	p.audio.leadInFrames = audioLeadInFrames(musicPlaying)
	p.audio.next()
	p.audio.source.discardAudio = false
	var outAudio []byte
	for _, raw := range buf {
		chunkOut, feedErr := p.audio.feed(raw)
		if feedErr != nil {
			p.cancel()
			return false
		}
		outAudio = append(outAudio, chunkOut...)
	}
	if len(p.audio.head) >= 19 && len(p.audio.tags) >= 8 && n.getOpusPrimer() == nil {
		n.storeOpusPrimer(speak, p.audio.head, p.audio.tags)
	}
	if closed {
		if err := p.audio.endSource(); err != nil {
			p.cancel()
			return false
		}
		if nextID != "" {
			outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
			if nextReady {
				p.audio.next()
				p.audio.source.discardAudio = false
				for _, raw := range nextBuf {
					chunkOut, feedErr := p.audio.feed(raw)
					if feedErr != nil {
						p.cancel()
						return false
					}
					outAudio = append(outAudio, chunkOut...)
				}
			}
			if nextClosed {
				if err := p.audio.endSource(); err != nil {
					p.cancel()
					return false
				}
			}
		}
	}

	if singleShotComplete {
		end := p.audio.finish()
		if len(end) == 0 {
			end = p.audio.finishSilence()
		}
		outAudio = append(outAudio, end...)
		n.mu.Lock()
		p.ttsInFlight = false
		p.llmFinished = true
		p.audioClosed = true
		delete(n.tts, preID)
		n.mu.Unlock()

		ans := spec.result.Answer
		voice := ans
		if spec.result.Route == "llm" {
			voice = speechText(voice)
		}
		if err := n.deferredPart(p, ans, voice, true); err != nil {
			p.cancel()
			return false
		}
		if err := n.downForTurn(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
			p.cancel()
			return false
		}
		if len(outAudio) > 0 {
			if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, outAudio)); err != nil {
				p.cancel()
				return false
			}
		}
		closeMsg := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
			MessageId: p.id, StreamId: int64(streamID),
			Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
		}}}
		closeBytes, err := (wire.Frame{Server: closeMsg, Prefix: []byte("AAPI")}).Marshal()
		if err != nil {
			p.cancel()
			return false
		}
		if err := n.downForTurn(p.ctx, websocket.MessageBinary, closeBytes); err != nil {
			p.cancel()
			return false
		}
		n.mu.Lock()
		if n.listenTurn == p {
			n.disarmListenLocked()
		}
		n.mu.Unlock()
		reply.Delivered(p.ctx)
		slog.Info("native_speculative_pre_tts_delivered", "request", p.reqTag(), "buffered_bytes", len(outAudio), "already_closed", true, "single_shot", true)
		return true
	}

	armNextWatchdog := false
	if closed {
		outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
		n.mu.Lock()
		if nextID != "" && !nextClosed {
			p.ttsID = nextID
			if nextReady {
				p.ttsSpeakID = nextID
			} else {
				armNextWatchdog = true
				if !p.audioWaiting {
					p.audioWaiting = true
					n.waitAudioAfter(p, keepaliveDelay(p.audio.duration(), p.audioClockStart(), 800*time.Millisecond))
				}
			}
			p.ttsInFlight = true
		} else {
			p.ttsInFlight = false
			if !p.audioWaiting {
				p.audioWaiting = true
				n.waitAudioAfter(p, keepaliveDelay(p.audio.duration(), p.audioClockStart(), 1000*time.Millisecond))
			}
		}
		n.mu.Unlock()
	}

	if err := n.downForTurn(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
		p.cancel()
		return false
	}
	if len(outAudio) > 0 {
		if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, outAudio)); err != nil {
			p.cancel()
			return false
		}
	}
	if armNextWatchdog {
		n.armTTSWatchdog(p, nextID, nextText, whisper)
	}
	slog.Info("native_speculative_pre_tts_delivered", "request", p.reqTag(), "buffered_bytes", len(outAudio), "already_closed", closed, "single_shot", false)
	return true
}

func logCloudShape(matched bool, r *response.TAliceResponseProto) {
	var ds []string
	for _, d := range r.GetResponse().GetDirectives() {
		ds = append(ds, d.GetType()+":"+d.GetName())
	}
	slog.Info("native_cloud_shape", "matched", matched, "directives", ds, "cards", len(r.GetResponse().GetCards()), "voice_text_bytes", len(r.GetVoiceResponse().GetOutputSpeech().GetText()))
}

func (n *Native) tryLaunchSpeculative(p *nativeRequest, text, norm, canonical string, force bool) {
	specRes, ok := n.resolver.(speculativeResolver)
	if !ok || !specRes.AllowsSpeculative() {
		return
	}
	routed, ok := n.resolver.(RoutedResolver)
	if !ok || ShouldUsePerRequestTTSMarkup(text) {
		return
	}
	// Pure read-only route preview (never consumes dialogue state or calls classifier LLM).
	decision := specRes.PreviewRoute(p.ctx, text)
	if (decision.Route != "llm" && decision.Route != "fastpath") || decision.Source == "dialogue_retry" || decision.Source == "dialogue_reset" || decision.Source == "bridge_configuration" {
		return
	}
	var fastAns string
	if decision.Route == "fastpath" {
		ans := decision.fastPathAnswer
		hasAns := decision.hasFastPath
		if !hasAns {
			fp, hasFP := n.resolver.(interface{ PreviewFastPath(string) (string, bool) })
			if !hasFP {
				return
			}
			ans, hasAns = fp.PreviewFastPath(text)
		}
		if !hasAns || strings.TrimSpace(ans) == "" {
			return
		}
		fastAns = ans
	}
	n.mu.Lock()
	if p.started || p.canceled || p.local || p.cloud || (!force && p.specAttempts >= 4) || p.spec != nil || p.specCandidate != norm || p.ctx.Err() != nil {
		n.mu.Unlock()
		return
	}
	p.specAttempts++
	// specCtx derives from p.ctx and is canceled on spec.abort(), stopSpecLocked, or p.cancel()
	// (never on normal return of tryLaunchSpeculative so async Pre-TTS goroutines are not aborted!).
	specCtx, specCancel := context.WithCancel(p.ctx)
	var preSplitter *sentenceSplitter
	if n.streamingTTSEnabled() {
		preSplitter = &sentenceSplitter{}
	}
	spec := &speculativeRun{
		text:        text,
		norm:        norm,
		canonical:   canonical,
		decision:    decision,
		ctx:         specCtx,
		cancel:      specCancel,
		started:     time.Now(),
		preSplitter: preSplitter,
		done:        make(chan struct{}),
	}
	p.spec = spec
	n.mu.Unlock()

	slog.Info("native_speculative_launch", "request", p.reqTag(), "route", decision.Route, "text_bytes", len(text))
	defer close(spec.done)
	launchPreTTS := func(chunk string) bool {
		return n.startSpecPreTTS(p, spec, chunk)
	}
	if decision.Route == "fastpath" {
		spec.result = Resolution{Route: "llm", Answer: fastAns, fastPath: true}
		// If static audio is already in RAM cache, skip live WAN TtsGenerate so
		// EndOfUtt replays locally in <1ms (and whisper turns still synthesize cleanly).
		if n.fastAudio != nil && isStaticFastPathPhrase(fastAns) && n.fastAudio.get(fastAns) != nil {
			return
		}
		if n.streamingTTSEnabled() {
			spec.handleCompleteForPreTTS(fastAns, launchPreTTS)
		}
		return
	}
	resolveCtx := llm.WithTraceTag(withSpeculativeRun(specCtx), p.reqTag())
	resolveCtx = llm.WithWebSearchStart(resolveCtx, func() {
		spec.markWebSearchStart()
	})
	resolveCtx = llm.WithResponseTelemetry(resolveCtx, func(rt llm.ResponseTelemetry) {
		spec.setTelemetry(rt)
	})
	resolveCtx = llm.WithTextDelta(resolveCtx, func(delta string) {
		spec.handleDeltaWithPreTTS(delta, launchPreTTS, func() {
			n.maybeLaunchSpecPreTTSNext(p, spec)
		})
	})
	resolveCtx = llm.WithTextDone(resolveCtx, func() {
		spec.handleTextDone(launchPreTTS, func() {
			n.maybeLaunchSpecPreTTSNext(p, spec)
		})
	})
	spec.result, spec.err = routed.ResolveDecision(resolveCtx, text, decision)
	if spec.err == nil && strings.TrimSpace(spec.result.Answer) != "" && n.streamingTTSEnabled() {
		// Instant cache hits return without streaming deltas; pre-synthesize as one clean chunk.
		spec.handleCompleteForPreTTS(spec.result.Answer, launchPreTTS)
	}
}

func (n *Native) recordTurnMetric(p *nativeRequest, route, query string, streamingTTS, specHit bool, decideMS int64, turnStart, firstDelta, firstTTS time.Time) {
	if n.Metrics == nil {
		return
	}
	now := time.Now()
	var ttftMS, firstTTSMS int64
	if !firstDelta.IsZero() {
		ttftMS = max(0, firstDelta.Sub(turnStart).Milliseconds())
	}
	if !firstTTS.IsZero() {
		firstTTSMS = max(0, firstTTS.Sub(turnStart).Milliseconds())
	} else if route != "yandex" {
		firstTTSMS = max(0, now.Sub(turnStart).Milliseconds())
	}
	var rt llm.ResponseTelemetry
	var ws bool
	if p != nil {
		rt = p.getTelemetry()
		ws = route == "llm" && (p.webSearchSeen.Load() || rt.WebSearchCalls > 0)
	}
	m := TurnMetric{
		Time:             now.UTC(),
		Route:            route,
		Model:            n.activeModelName(),
		WebSearch:        ws,
		WebSearchMS:      rt.WebSearchMS,
		InputTokens:      rt.InputTokens,
		CachedTokens:     rt.CachedTokens,
		CacheWriteTokens: rt.CacheWriteTokens,
		StreamingTTS:     streamingTTS,
		SpeculativeHit:   specHit,
		DecideMS:         decideMS,
		LLMTTFTMS:        ttftMS,
		FirstTTSMS:       firstTTSMS,
		TotalMS:          max(0, now.Sub(turnStart).Milliseconds()),
	}
	n.Metrics.Record(m)
}
