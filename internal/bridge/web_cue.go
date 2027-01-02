package bridge

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	"google.golang.org/protobuf/proto"
)

var webSearchCueTexts = []string{
	"Секундочку.",
	"Сейчас гляну.",
	"Так, сейчас посмотрю.",
	"Погоди секунду.",
	"Уже смотрю.",
	"Сейчас найду.",
	"Ага, сейчас гляну.",
	"Одну секунду.",
	"Так, давай посмотрим.",
	"Сейчас, проверю быстренько.",
	"Подожди чуть-чуть.",
	"Хм, сейчас гляну.",
	"Минуточку.",
	"Погоди, сейчас посмотрю.",
	"Так-так, сейчас найду.",
	"Сейчас уточню.",
	"Пару секунд.",
	"Сейчас посмотрю, что там.",
	"Давай гляну.",
	"Секунду, сейчас найду.",
	"Подожди секундочку.",
	"Ага, уже смотрю.",
}

const maxWebCueBytes = 64 * 1024

var syntheticCueStreamSeq atomic.Uint32

func nextSyntheticCueStreamID() uint32 {
	// High positive even ID so it never collides with Yandex UniProxy stream IDs (2, 4, 6...).
	return 0x40000000 + 2*syntheticCueStreamSeq.Add(1)
}

type cachedAudioCue struct {
	text       string
	speak      *server.TServerMessage
	rawPages   [][]byte
	durationMS int64
}

type webCueCache struct {
	mu      sync.Mutex
	cues    map[string]*cachedAudioCue
	lastIdx int
}

func newWebCueCache() *webCueCache {
	return &webCueCache{
		cues:    make(map[string]*cachedAudioCue, len(webSearchCueTexts)),
		lastIdx: -1,
	}
}

var defaultWebCueCache = newWebCueCache()

func (c *webCueCache) pickNext() (string, *cachedAudioCue) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(webSearchCueTexts) == 0 {
		return "", nil
	}
	idx := (c.lastIdx + 1) % len(webSearchCueTexts)
	c.lastIdx = idx
	text := webSearchCueTexts[idx]
	return text, c.cues[text]
}

// pickCached rotates across already-cached cues for instant 0ms splicing onto
// an already-open progress stream without issuing a live TTS round-trip.
func (c *webCueCache) pickCached() (string, *cachedAudioCue) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cues) == 0 || len(webSearchCueTexts) == 0 {
		return "", nil
	}
	for step := 1; step <= len(webSearchCueTexts); step++ {
		idx := (c.lastIdx + step) % len(webSearchCueTexts)
		text := webSearchCueTexts[idx]
		if cached := c.cues[text]; cached != nil {
			c.lastIdx = idx
			return text, cached
		}
	}
	for text, cached := range c.cues {
		if cached != nil {
			return text, cached
		}
	}
	return "", nil
}

func (c *webCueCache) put(text string, speak *server.TServerMessage, pages [][]byte, durationMS int64) {
	if text == "" || speak == nil || len(pages) == 0 {
		return
	}
	clonedPages := make([][]byte, len(pages))
	for i, pg := range pages {
		cp := make([]byte, len(pg))
		copy(cp, pg)
		clonedPages[i] = cp
	}
	if durationMS < 150 {
		durationMS = 500
	}
	c.mu.Lock()
	c.cues[text] = &cachedAudioCue{
		text:       text,
		speak:      proto.Clone(speak).(*server.TServerMessage),
		rawPages:   clonedPages,
		durationMS: durationMS,
	}
	c.mu.Unlock()
}

func (n *Native) cueCache() *webCueCache {
	if n.webCues != nil {
		return n.webCues
	}
	return defaultWebCueCache
}

const defaultSlowCueDelay = 1000 * time.Millisecond

// startEarlyCueTimer schedules a natural filler phrase when SearchCues is
// explicitly enabled and an LLM turn takes longer than SlowCueDelay (default
// 1000ms) before emitting its first text token. Real web_search turns fire
// immediately on the onWebSearchStart SSE event (triggerWebSearchCue) rather
// than on a blind 350ms false-positive regex timer. Cancelled immediately on
// the first text delta or turn completion so fast replies stay completely clean.
func (n *Native) startEarlyCueTimer(p *nativeRequest, _ string) func() {
	if !n.searchCuesEnabled() {
		return func() {}
	}
	delay := n.SlowCueDelay
	if delay <= 0 {
		delay = defaultSlowCueDelay
	}
	stop := make(chan struct{})
	var once sync.Once
	cancel := func() { once.Do(func() { close(stop) }) }
	n.wg.Go(func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-stop:
			return
		case <-p.ctx.Done():
			return
		case <-timer.C:
		}
		if p.firstDeltaSeen.Load() {
			return
		}
		n.waitWhisperReady(p)
		select {
		case <-stop:
			return
		case <-p.ctx.Done():
			return
		default:
		}
		n.triggerWebSearchCue(p)
	})
	return cancel
}

// triggerWebSearchCue emits an instant audible cue the moment OpenAI begins a
// live web_search, eliminating 1.5-3.5s of dead air while keeping the Ogg Opus
// stream open for 0ms splicing of the real answer.
func (n *Native) triggerWebSearchCue(p *nativeRequest) {
	if !n.searchCuesEnabled() {
		return
	}
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.soundRequest != nil || p.inputWhisper || p.firstDeltaSeen.Load() || p.cueFired {
		n.mu.Unlock()
		return
	}
	if p.streaming {
		if p.earlyStream || p.ttsInFlight || !p.audioStarted || p.audioStream == 0 || p.audioClosed {
			n.mu.Unlock()
			return
		}
		cueText, cached := n.cueCache().pickNext()
		if cueText == "" {
			n.mu.Unlock()
			return
		}
		p.cueFired = true
		if p.stopProgress != nil {
			cancelProg := p.stopProgress
			p.stopProgress = nil
			defer cancelProg()
		}
		p.earlyStream = true
		p.audioIsProgress = false
		p.listenOnStreamStart = true
		streamID := p.audioStream
		ready := p.streamReady
		if cached == nil {
			// Cache cold for this rotated phrase: synthesize live onto the already-open
			// progress stream and capture it into RAM so every phrase in the 22-phrase
			// rotation warms up instead of getting stuck on the first cached phrase.
			cueID := newID()
			p.ttsID = cueID
			p.ttsInFlight = true
			p.cueCaptureID = cueID
			p.cueCaptureText = cueText
			p.cueCaptureStream = 0
			p.cueCapturePages = nil
			p.cueCaptureBytes = 0
			p.cueCaptureSpeak = nil
			n.tts[cueID] = p
			n.mu.Unlock()

			n.wg.Go(func() {
				if ready != nil {
					select {
					case <-ready:
					case <-p.ctx.Done():
						return
					}
				}
				n.keepaliveEarlyStream(p)
				slog.Info("native_web_search_cue_live_spliced", "request", p.reqTag())
				if err := n.sendTtsGenerate(p.ctx, cueID, cueText, false); err != nil {
					p.cancel()
					return
				}
				n.armTTSWatchdog(p, cueID, cueText, false)
			})
			return
		}
		n.mu.Unlock()

		n.wg.Go(func() {
			if ready != nil {
				select {
				case <-ready:
				case <-p.ctx.Done():
					return
				}
			}
			n.keepaliveEarlyStream(p)

			n.serverMu.Lock()
			defer n.serverMu.Unlock()
			n.mu.Lock()
			if p.canceled || p.ctx.Err() != nil || p.audioClosed || p.ttsInFlight || p.firstDeltaSeen.Load() {
				n.mu.Unlock()
				return
			}
			p.audioWaiting = false
			p.audioWaitGen++
			if p.firstTTSAt.IsZero() {
				p.firstTTSAt = time.Now()
			}
			n.mu.Unlock()

			p.audio.next()
			p.audio.source.discardAudio = false
			var outAudio []byte
			for _, raw := range cached.rawPages {
				chunkOut, feedErr := p.audio.feed(raw)
				if feedErr != nil {
					p.cancel()
					return
				}
				outAudio = append(outAudio, chunkOut...)
			}
			if err := p.audio.endSource(); err != nil {
				p.cancel()
				return
			}
			outAudio = append(outAudio, p.audio.flushPending(0, 0)...)

			n.mu.Lock()
			if !p.canceled && p.ctx.Err() == nil && !p.ttsInFlight && !p.audioWaiting && !p.audioClosed {
				p.audioWaiting = true
				delay := keepaliveDelay(p.audio.duration(), p.audioClockStart(), 1000*time.Millisecond)
				n.waitAudioAfter(p, delay)
			}
			n.mu.Unlock()

			if len(outAudio) > 0 {
				if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, outAudio)); err != nil {
					p.cancel()
					return
				}
			}
			slog.Info("native_web_search_cue_spliced", "request", p.reqTag(), "stream", streamID, "bytes", len(outAudio))
		})
		return
	}
	if p.stopProgress != nil {
		cancelProg := p.stopProgress
		p.stopProgress = nil
		defer cancelProg()
	}
	cueText, cached := n.cueCache().pickNext()
	if cueText == "" {
		n.mu.Unlock()
		return
	}

	p.cueFired = true
	p.local = true
	p.streaming = true
	p.earlyStream = true
	p.listenOnStreamStart = true
	p.responseID = newID()
	ready := make(chan struct{})
	p.streamReady = ready
	gated := p.gated

	if cached != nil {
		streamID := nextSyntheticCueStreamID()
		p.audioStream = streamID
		p.audioStarted = true
		p.ttsInFlight = false
		n.mu.Unlock()

		n.wg.Go(func() {
			if gated {
				n.wg.Go(func() {
					if err := n.sendCancel(p.ctx, p.id); err != nil {
						p.cancel()
					}
				})
			} else {
				if n.ack(p) != nil {
					close(ready)
					p.cancel()
					return
				}
			}
			if n.sendDeferredStart(p) != nil {
				close(ready)
				p.cancel()
				return
			}
			if n.deferredPart(p, "", "", false) != nil {
				close(ready)
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			close(ready)
			n.keepaliveEarlyStream(p)

			n.serverMu.Lock()
			defer n.serverMu.Unlock()
			n.mu.Lock()
			if p.canceled || p.ctx.Err() != nil {
				n.mu.Unlock()
				return
			}
			speak := proto.Clone(cached.speak).(*server.TServerMessage)
			if ev := speak.GetEvent(); ev != nil && ev.Header != nil {
				ev.Header.RefMessageId = p.id
				ev.Header.StreamId = new(int64(streamID))
				if ref := ev.Header.SubRequestRef; ref != nil {
					ref.MessageId = p.id
					ref.RequestId = p.requestID
				}
			}
			speakBytes, err := (wire.Frame{Server: speak, Prefix: []byte("AAPI")}).Marshal()
			if err != nil {
				n.mu.Unlock()
				p.cancel()
				return
			}
			musicPlaying := p.musicPlaying
			n.mu.Unlock()
			p.audio.leadInFrames = audioLeadInFrames(musicPlaying)
			p.audio.next()
			p.audio.source.discardAudio = false
			var outAudio []byte
			for _, raw := range cached.rawPages {
				chunkOut, feedErr := p.audio.feed(raw)
				if feedErr != nil {
					p.cancel()
					return
				}
				outAudio = append(outAudio, chunkOut...)
			}
			if err := p.audio.endSource(); err != nil {
				p.cancel()
				return
			}
			outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
			n.mu.Lock()
			now := time.Now()
			if p.firstTTSAt.IsZero() {
				p.firstTTSAt = now
			}
			if p.audioOpenedAt.IsZero() {
				p.audioOpenedAt = now
			}
			if !p.ttsInFlight && !p.audioWaiting {
				p.audioWaiting = true
				delay := keepaliveDelay(p.audio.duration(), p.audioClockStart(), 1000*time.Millisecond)
				n.waitAudioAfter(p, delay)
			}
			n.mu.Unlock()

			if err := n.downForTurn(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
				p.cancel()
				return
			}
			if len(outAudio) > 0 {
				if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, outAudio)); err != nil {
					p.cancel()
					return
				}
			}
			slog.Info("native_web_search_cue_cached", "request", p.reqTag(), "stream", streamID, "bytes", len(outAudio))
		})
		return
	}

	// Cache cold: synthesize live via Yandex TTS and capture its TtsSpeak + Ogg pages
	// into the RAM cue cache for all subsequent web_search turns (<5ms, 0 WAN RTT).
	cueID := newID()
	p.ttsID = cueID
	p.ttsInFlight = true
	p.cueCaptureID = cueID
	p.cueCaptureText = cueText
	p.cueCaptureStream = 0
	p.cueCapturePages = nil
	p.cueCaptureBytes = 0
	p.cueCaptureSpeak = nil
	n.tts[cueID] = p
	n.mu.Unlock()

	n.wg.Go(func() {
		var cancelErrCh chan error
		if gated {
			cancelErrCh = make(chan error, 1)
			n.wg.Go(func() {
				cancelErrCh <- n.sendCancel(p.ctx, p.id)
			})
		} else {
			if n.ack(p) != nil {
				close(ready)
				p.cancel()
				return
			}
		}
		if n.sendDeferredStart(p) != nil {
			close(ready)
			p.cancel()
			return
		}
		if n.deferredPart(p, "", "", false) != nil {
			close(ready)
			n.abortOpenStream(p)
			p.cancel()
			return
		}
		close(ready)
		n.keepaliveEarlyStream(p)
		if cancelErrCh != nil {
			if <-cancelErrCh != nil {
				n.abortOpenStream(p)
				p.cancel()
				return
			}
		}
		slog.Info("native_web_search_cue_live", "request", p.reqTag())
		if err := n.sendTtsGenerate(p.ctx, cueID, cueText, false); err != nil {
			n.abortOpenStream(p)
			p.cancel()
			return
		}
		n.armTTSWatchdog(p, cueID, cueText, false)
	})
}

func (n *Native) finishCueCaptureLocked(p *nativeRequest) {
	if p.cueCaptureID == "" || p.cueCaptureSpeak == nil || len(p.cueCapturePages) == 0 {
		p.cueCaptureID = ""
		p.cueCaptureText = ""
		p.cueCaptureSpeak = nil
		p.cueCaptureStream = 0
		p.cueCapturePages = nil
		p.cueCaptureBytes = 0
		return
	}
	durationMS := int64(p.audio.granule / 48)
	n.cueCache().put(p.cueCaptureText, p.cueCaptureSpeak, p.cueCapturePages, durationMS)
	p.cueCaptureID = ""
	p.cueCaptureText = ""
	p.cueCaptureSpeak = nil
	p.cueCaptureStream = 0
	p.cueCapturePages = nil
	p.cueCaptureBytes = 0
}

type cachedOpusPrimer struct {
	speak    *server.TServerMessage
	rawPages []byte
}

type opusPrimerCache struct {
	mu     sync.Mutex
	primer *cachedOpusPrimer
}

func (c *opusPrimerCache) get() *cachedOpusPrimer {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.primer
}

func (c *opusPrimerCache) put(speak *server.TServerMessage, head, tags []byte) {
	if c == nil || speak == nil || len(head) < 19 || len(tags) < 8 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.primer != nil {
		return
	}
	var o oggSpeech
	o.serial = 0x51534250 // "QSBP"
	var raw []byte
	raw = o.appendPage(raw, head, 2, 0)
	raw = o.appendPage(raw, tags, 0, 0)
	raw = o.appendPage(raw, []byte{0xf8, 0xff, 0xfe}, 4, 960)
	c.primer = &cachedOpusPrimer{
		speak:    proto.Clone(speak).(*server.TServerMessage),
		rawPages: raw,
	}
}

func (n *Native) getOpusPrimer() *cachedOpusPrimer {
	if n.opusPrimer == nil {
		return nil
	}
	return n.opusPrimer.get()
}

func (n *Native) storeOpusPrimer(speak *server.TServerMessage, head, tags []byte) {
	if n.opusPrimer == nil {
		return
	}
	n.opusPrimer.put(speak, head, tags)
}

// extractOggHeadAndTags reads OpusHead and OpusTags packets from the opening
// pages of a raw Ogg Opus TTS frame without full audio decoding.
func extractOggHeadAndTags(b []byte) (head, tags []byte, ok bool) {
	for len(b) >= 27 && (head == nil || tags == nil) {
		if string(b[:4]) != "OggS" || b[4] != 0 {
			return nil, nil, false
		}
		count := int(b[26])
		if len(b) < 27+count {
			return nil, nil, false
		}
		size := 27 + count
		for _, v := range b[27 : 27+count] {
			size += int(v)
		}
		if len(b) < size {
			return nil, nil, false
		}
		page := b[:size]
		if oggChecksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
			return nil, nil, false
		}
		pos := 27 + count
		var pkt []byte
		for _, v := range page[27 : 27+count] {
			pkt = append(pkt, page[pos:pos+int(v)]...)
			pos += int(v)
			if v == 255 {
				continue
			}
			if head == nil && len(pkt) >= 19 && bytes.HasPrefix(pkt, []byte("OpusHead")) {
				head = bytes.Clone(pkt)
			} else if head != nil && tags == nil && len(pkt) >= 8 && bytes.HasPrefix(pkt, []byte("OpusTags")) {
				tags = bytes.Clone(pkt)
			}
			pkt = pkt[:0]
		}
		b = b[size:]
	}
	return head, tags, head != nil && tags != nil
}

const (
	maxFastAudioCacheEntries = 64
	maxFastAudioEntryBytes   = 64 * 1024
)

type cachedStaticTTS struct {
	speak    *server.TServerMessage
	rawPages [][]byte
	lastUsed time.Time
}

// ttsAudioCache is a small bounded RAM LRU cache for static non-whisper fastpath
// replies (greetings, thanks, praise, status confirmations) so repeat turns play
// locally in <1ms with zero Yandex TTS WAN RTT.
type ttsAudioCache struct {
	mu      sync.Mutex
	maxSize int
	entries map[string]*cachedStaticTTS
}

func newTTSAudioCache(maxSize int) *ttsAudioCache {
	if maxSize <= 0 {
		maxSize = maxFastAudioCacheEntries
	}
	return &ttsAudioCache{
		maxSize: maxSize,
		entries: make(map[string]*cachedStaticTTS, maxSize),
	}
}

func (c *ttsAudioCache) get(text string) *cachedStaticTTS {
	if c == nil || text == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent := c.entries[text]
	if ent != nil {
		ent.lastUsed = time.Now()
	}
	return ent
}

func (c *ttsAudioCache) put(text string, speak *server.TServerMessage, pages [][]byte) {
	if c == nil || text == "" || speak == nil || len(pages) == 0 {
		return
	}
	clonedPages := make([][]byte, len(pages))
	for i, pg := range pages {
		cp := make([]byte, len(pg))
		copy(cp, pg)
		clonedPages[i] = cp
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, exists := c.entries[text]; exists {
		ent.speak = proto.Clone(speak).(*server.TServerMessage)
		ent.rawPages = clonedPages
		ent.lastUsed = now
		return
	}
	if len(c.entries) >= c.maxSize {
		var victimKey string
		var victimTime time.Time
		for k, v := range c.entries {
			if victimKey == "" || v.lastUsed.Before(victimTime) {
				victimKey = k
				victimTime = v.lastUsed
			}
		}
		if victimKey != "" {
			delete(c.entries, victimKey)
		}
	}
	c.entries[text] = &cachedStaticTTS{
		speak:    proto.Clone(speak).(*server.TServerMessage),
		rawPages: clonedPages,
		lastUsed: now,
	}
}

func isStaticFastPathPhrase(speech string) bool {
	speech = strings.TrimSpace(speech)
	if speech == "" || len(speech) > 120 || strings.Contains(speech, "<speaker") {
		return false
	}
	// Exclude dynamic Russian spoken time/date answers ("Сейчас четырнадцать часов...",
	// "Сегодня четверг, второе января.") which contain no ASCII digits yet vary constantly.
	if strings.HasPrefix(speech, "Сейчас ") || strings.HasPrefix(speech, "Сегодня ") {
		return false
	}
	for i := 0; i < len(speech); i++ {
		if speech[i] >= '0' && speech[i] <= '9' {
			return false
		}
	}
	return true
}

func (n *Native) finishFastAudioCaptureLocked(p *nativeRequest) {
	if p.fastAudioCaptureID == "" || p.fastAudioCaptureSpeak == nil || len(p.fastAudioCapturePages) == 0 {
		p.fastAudioCaptureID = ""
		p.fastAudioCaptureText = ""
		p.fastAudioCaptureStream = 0
		p.fastAudioCaptureSpeak = nil
		p.fastAudioCapturePages = nil
		p.fastAudioCaptureBytes = 0
		return
	}
	if n.fastAudio != nil {
		n.fastAudio.put(p.fastAudioCaptureText, p.fastAudioCaptureSpeak, p.fastAudioCapturePages)
	}
	p.fastAudioCaptureID = ""
	p.fastAudioCaptureText = ""
	p.fastAudioCaptureStream = 0
	p.fastAudioCaptureSpeak = nil
	p.fastAudioCapturePages = nil
	p.fastAudioCaptureBytes = 0
}
