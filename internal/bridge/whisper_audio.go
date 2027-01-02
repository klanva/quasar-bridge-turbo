package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	opus "github.com/skrashevich/go-opus"
	platformaudio "github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

const (
	whisperAudioLimit     = 192 * 1024
	maxWhisperSamples     = 16000 * 10 // 10s @ 16kHz
	whisperFrameLen       = 400        // 25ms @ 16kHz
	whisperFrameHop       = 160        // 10ms @ 16kHz
	whisperEnergyBlock    = 80         // gcd(whisperFrameLen, whisperFrameHop)
	whisperMinLag         = 40         // 400Hz max F0
	whisperMaxLag         = 200        // 80Hz min F0
	whisperPeakRatio      = 0.2        // exact full-utterance peak-relative gate
	whisperMinActive          = 35
	whisperMinPeakEnergy      = whisperFrameLen * 1e-10 // sqrt(e/400) >= 1e-5
	whisperMinFrameEnergy     = whisperMinPeakEnergy * whisperPeakRatio * whisperPeakRatio
	whisperLowContrastRatio   = 16.0   // >=12 dB p95/p05 dynamic range between speech and background floor
	whisperLowContrastFloor   = 2.5e-8 // 1e-8 * (400/160), matching speechEnds 10ms->25ms scaling
	whisperNoiseGateFactor    = 4.0    // active frames must also exceed p05 noise floor by +6 dB (2x RMS)
	whisperMaxHumanZCR        = 0.58   // >9.3k crossings/s median is steady steam/hiss, not whispered speech
	whisperMinHumanR1         = -0.35  // lag-1 autocorr < -0.35 indicates dominant >4.5kHz steam/electronic hiss
	whisperStrongVoicedCorr   = 0.52   // strong vocal-cord F0 periodicity per frame
	whisperRunVoicedCorr      = 0.48   // contiguous voiced vowel streak threshold
	whisperMaxVoicedStrong    = 22     // >=220ms strong periodic pitch is voiced speech, not whisper
	whisperMaxVoicedRun       = 10     // >=100ms unbroken periodic pitch is voiced speech, not whisper
	whisperStationaryMinFrame = 200    // >=2s clip for stationary appliance occupancy veto
	whisperStationaryOcc      = 0.85   // >85% frames active across >=2s clip
	whisperStationaryMaxSNR   = 15.0   // <15 dB p95/p05 dynamic range
)

// Experimental acoustic heuristic calibrated on this speaker. No audio is
// written to disk or sent to an additional service. Unknown input stays normal.
func (n *Native) collectWhisperAudio(data []byte) {
	if !n.autoWhisperEnabled() || len(data) < 4 {
		return
	}
	received := time.Now()
	stream := int64(binary.BigEndian.Uint32(data[:4]))
	n.mu.Lock()
	p := n.micStreams[stream]
	if p == nil && len(n.micStreams) == 0 && len(n.requests) > 0 {
		for _, cand := range n.requests {
			if cand.canceled || cand.ctx.Err() != nil {
				cand.audioInput = nil
				cand.audioInputBytes = 0
				cand.inputTiming = speechTiming{}
				cand.whisperStream = nil
				cand.audioInputDone = true
				continue
			}
			if cand.header != nil && cand.header.GetStreamId() == stream && !cand.audioInputDone {
				p = cand
				break
			}
		}
	}
	if p == nil || p.audioInputDone {
		n.mu.Unlock()
		return
	}
	if p.canceled || p.ctx.Err() != nil {
		p.audioInput = nil
		p.audioInputBytes = 0
		p.inputTiming = speechTiming{}
		p.whisperStream = nil
		p.audioInputDone = true
		delete(n.micStreams, stream)
		n.mu.Unlock()
		return
	}
	payload := data[4:]
	if p.audioInputBytes+len(payload) > whisperAudioLimit {
		p.audioInput = nil
		p.audioInputBytes = 0
		p.inputTiming = speechTiming{}
		p.whisperStream = nil
		p.audioInputDone = true
		delete(n.micStreams, stream)
		n.mu.Unlock()
		return
	}
	if p.audioInputBytes == 0 {
		if (len(payload) >= 4 && payload[0] == 'O' && payload[1] == 'g' && payload[2] == 'g' && payload[3] == 'S') ||
			(len(payload) > 0 && len(payload) < 4 && bytes.HasPrefix([]byte("OggS"), payload)) {
			p.whisperStream = newWhisperStream()
		} else {
			p.audioInput = make([]byte, 0, 8192)
		}
	}
	p.audioInputBytes += len(payload)
	if len(payload) > 0 && len(p.inputTiming.chunks) < 1024 {
		p.inputTiming.chunks = append(p.inputTiming.chunks, speechChunk{end: p.audioInputBytes, at: received})
	}
	ws := p.whisperStream
	if ws != nil {
		ws.Enqueue(payload)
	} else {
		p.audioInput = append(p.audioInput, payload...)
	}
	n.mu.Unlock()
	if ws != nil {
		ws.Drain()
	}
}

// Start before handing the request to any resolver. The audio buffer has
// been detached under n.mu. No other goroutine appends to it after this point.
func (n *Native) startWhisper(p *nativeRequest, audio []byte, timing speechTiming) {
	p.whisperDone = make(chan struct{})
	n.wg.Go(func() {
		defer close(p.whisperDone)
		if p.ctx.Err() != nil {
			return
		}
		start := time.Now()
		var decoder platformaudio.Decoder
		decoder.PageDone = timing.pageDone
		pcm, err := decoder.Feed(audio, true, 16000*10)
		if err != nil {
			slog.Info("acoustic_whisper_unavailable", "request", requestTag(p.id), "audio_bytes", len(audio), "reason", err.Error())
			return
		}
		if p.ctx.Err() != nil {
			return
		}
		timing.report(requestTag(p.id), pcm, len(audio))
		m := acousticWhisper(pcm)
		w, suppressed := effectiveWhisper(m)
		p.inputWhisper = w
		slog.Info("acoustic_whisper", "request", requestTag(p.id), "whisper", w, "raw_whisper", m.Whisper, "low_contrast", m.LowContrast, "suppressed", suppressed, "snr_db", math.Round(m.SNRDB*10)/10, "active_frames", m.Active, "active_ratio", math.Round(m.ActiveRatio*1000)/1000, "voiced_run", m.MaxVoicedRun, "voiced_strong", m.VoicedStrong, "r1", math.Round(m.MedianR1*1000)/1000, "zcr", m.ZCR, "periodicity", m.Periodicity, "voiced_fraction", m.Voiced, "elapsed_ms", time.Since(start).Milliseconds())
	})
}

func decodeWhisperOpus(b []byte) (pcm []float32, err error) {
	// Bound both compressed input and decoded duration, reject malformed streams.
	if len(b) > whisperAudioLimit {
		return nil, errors.New("audio limit")
	}
	var decoder platformaudio.Decoder
	return decoder.Feed(b, true, maxWhisperSamples)
}

type whisperMetrics struct {
	Active                   int
	TotalFrames              int
	ZCR, Periodicity, Voiced float64
	MedianR1                 float64
	SNRDB                    float64
	ActiveRatio              float64
	VoicedStrong             int
	MaxVoicedRun             int
	LowContrast              bool
	Whisper                  bool
}

func energyEnvelopeStats(energies []float64) (noise05, signal95, robustPeak98, snrDB float64, lowContrast bool) {
	if len(energies) < 20 {
		return 0, 0, 0, 0, false
	}
	slices.Sort(energies)
	noise05 = energies[len(energies)/20]
	signal95 = energies[len(energies)*95/100]
	robustPeak98 = energies[len(energies)*98/100]
	lowContrast = signal95 < max(whisperLowContrastFloor, noise05*whisperLowContrastRatio)
	if signal95 > 0 {
		snrDB = 10 * math.Log10(max(signal95, 1e-12)/max(noise05, 1e-12))
	}
	return noise05, signal95, robustPeak98, snrDB, lowContrast
}

// selectWhisperMetrics prefers the post-spotter command stream (diag.Tail) on
// chained 2-stream VoiceInput turns so pre-spotter full-volume music or room
// chatter never pollutes the whisper decision.
func selectWhisperMetrics(full whisperMetrics, diag whisperDiag) (chosen whisperMetrics, usedTail bool) {
	if diag.Streams >= 2 && diag.Tail.Active >= whisperMinActive {
		if full.LowContrast && diag.Tail.LowContrast && full.TotalFrames >= whisperStationaryMinFrame {
			return full, false
		}
		return diag.Tail, true
	}
	return full, false
}

// effectiveWhisper suppresses acoustic whisper false positives caused by steady
// appliance/steam hiss, low-contrast background noise, or sustained voiced
// vowels drowned in kitchen noise while allowing real whispers even when
// speaker music is active and ducked during listening.
func effectiveWhisper(m whisperMetrics) (whisper bool, suppressed string) {
	if !m.Whisper {
		return false, ""
	}
	if m.LowContrast && m.TotalFrames >= whisperStationaryMinFrame {
		return false, "low_contrast"
	}
	if m.MaxVoicedRun >= whisperMaxVoicedRun || m.VoicedStrong >= whisperMaxVoicedStrong {
		return false, "voiced_speech"
	}
	if m.ZCR > whisperMaxHumanZCR || m.MedianR1 < whisperMinHumanR1 {
		return false, "hiss"
	}
	if m.TotalFrames >= whisperStationaryMinFrame && m.ActiveRatio > whisperStationaryOcc && m.SNRDB < whisperStationaryMaxSNR {
		return false, "stationary_noise"
	}
	return true, ""
}

type whisperDiag struct {
	PCMMS   int
	Frames  int
	Streams int
	Tail    whisperMetrics
}

type whisperFrameFeature struct {
	energy   float64
	zcr      float64
	corr     float64
	r1       float64
	computed bool
}

// whisperStream incrementally parses complete CRC-verified Ogg pages, decodes
// Opus packets to 16kHz PCM, maintains exact 80-sample block energy prefix
// sums, and computes per-frame ZCR and autocorrelation incrementally as frames
// arrive. Because peakE is monotonically non-decreasing, any frame below
// peakE*0.04 at arrival can never become active later, so Finish/Snapshot is
// O(N_frames) sorting (<1ms) with exact full-utterance parity.
type whisperStream struct {
	inMu       sync.Mutex
	pendingRaw []byte

	decMu           sync.Mutex
	dec             opus.Decoder
	hasDec          bool
	scratch         []float32
	raw             []byte
	packet          []byte
	headers         int
	streams         int
	lastStreamStart int
	totalIn         int
	capped          bool
	failed          error
	pcm             []float32
	sumSq           []float64
	blks            int
	frames          []whisperFrameFeature
	peakE           float64
	frameBuf        [whisperFrameLen]float32
	pageEnds        []struct{ end, samples int }
}

func newWhisperStream() *whisperStream {
	return &whisperStream{
		scratch: make([]float32, 1920),
		pcm:     make([]float32, 0, 16000),
		sumSq:   make([]float64, 1, 256),
		frames:  make([]whisperFrameFeature, 0, 128),
	}
}

// Enqueue appends raw Ogg bytes quickly under a short leaf mutex (safe to call under Native.mu).
func (s *whisperStream) Enqueue(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	s.inMu.Lock()
	s.pendingRaw = append(s.pendingRaw, chunk...)
	s.inMu.Unlock()
}

// Drain parses and decodes all complete CRC-verified Ogg pages queued so far.
// Uses TryLock so the client WebSocket reader never stalls behind a concurrent
// snapshot/finish; any queued bytes remain safely in pendingRaw for the next pass.
func (s *whisperStream) Drain() {
	if !s.decMu.TryLock() {
		return
	}
	defer s.decMu.Unlock()
	s.drainLocked()
}

func (s *whisperStream) drainLocked() {
	s.inMu.Lock()
	if len(s.pendingRaw) > 0 {
		s.raw = append(s.raw, s.pendingRaw...)
		s.pendingRaw = s.pendingRaw[:0]
	}
	s.inMu.Unlock()

	if s.failed != nil || s.capped || len(s.raw) == 0 {
		return
	}
	if s.totalIn+len(s.raw) > whisperAudioLimit {
		s.failed = errors.New("audio limit")
		s.raw = nil
		return
	}
	b := s.raw
	consumedBytes := 0
	for len(b) >= 27 {
		if string(b[:4]) != "OggS" || b[4] != 0 {
			s.failed = errors.New("invalid ogg")
			return
		}
		count := int(b[26])
		if len(b) < 27+count {
			break
		}
		size := 27 + count
		for _, v := range b[27 : 27+count] {
			size += int(v)
		}
		if len(b) < size {
			break
		}
		page := b[:size]
		if oggChecksum(page) != binary.LittleEndian.Uint32(page[22:26]) {
			s.failed = errors.New("ogg checksum")
			return
		}
		b = b[size:]
		consumedBytes += size
		pos := 27 + count
		for _, v := range page[27 : 27+count] {
			s.packet = append(s.packet, page[pos:pos+int(v)]...)
			pos += int(v)
			if len(s.packet) > 65536 {
				s.failed = errors.New("packet limit")
				return
			}
			if v == 255 {
				continue
			}
			if bytes.HasPrefix(s.packet, []byte("OpusHead")) {
				if len(s.packet) < 19 || s.packet[9] != 1 || s.packet[18] != 0 {
					s.failed = errors.New("unsupported audio")
					return
				}
				d, err := opus.NewDecoderWithOutput(16000, 1)
				if err != nil {
					s.failed = err
					return
				}
				s.dec = d
				s.hasDec = true
				s.headers = 0
				s.streams++
				s.lastStreamStart = len(s.pcm)
			} else if bytes.HasPrefix(s.packet, []byte("OpusTags")) {
				if s.headers == 0 {
					s.failed = errors.New("tags before head")
					return
				}
				if s.headers > 1 {
					s.packet = s.packet[:0]
					continue
				}
			} else {
				if s.headers < 2 || !s.hasDec {
					s.failed = errors.New("missing audio headers")
					return
				}
				n, err := s.dec.DecodeToFloat32(s.packet, s.scratch)
				if err != nil {
					s.failed = err
					return
				}
				if n < 0 || n > len(s.scratch) {
					s.failed = errors.New("sample limit")
					return
				}
				if len(s.pcm)+n > maxWhisperSamples {
					s.capped = true
					s.packet = s.packet[:0]
					s.raw = nil
					s.updateSumSqLocked()
					return
				}
				s.pcm = append(s.pcm, s.scratch[:n]...)
			}
			s.headers++
			s.packet = s.packet[:0]
		}
		if len(s.pageEnds) < 1024 {
			s.pageEnds = append(s.pageEnds, struct{ end, samples int }{s.totalIn + consumedBytes, len(s.pcm)})
		}
	}
	s.totalIn += consumedBytes
	if len(b) == 0 {
		s.raw = s.raw[:0]
	} else if consumedBytes > 0 {
		n := copy(s.raw, b)
		s.raw = s.raw[:n]
	}
	s.updateSumSqLocked()
}

func (s *whisperStream) updateSumSqLocked() {
	availBlocks := len(s.pcm) / whisperEnergyBlock
	if availBlocks > s.blks {
		if len(s.sumSq) == 0 {
			s.sumSq = append(s.sumSq, 0)
		}
		acc := s.sumSq[len(s.sumSq)-1]
		for b := s.blks; b < availBlocks; b++ {
			blk := s.pcm[b*whisperEnergyBlock : (b+1)*whisperEnergyBlock]
			var s0, s1, s2, s3 float32
			for i := 0; i < whisperEnergyBlock; i += 4 {
				v0, v1, v2, v3 := blk[i], blk[i+1], blk[i+2], blk[i+3]
				s0 += v0 * v0
				s1 += v1 * v1
				s2 += v2 * v2
				s3 += v3 * v3
			}
			acc += float64(s0+s1) + float64(s2+s3)
			s.sumSq = append(s.sumSq, acc)
		}
		s.blks = availBlocks
	}
	s.updateFramesLocked()
}

func (s *whisperStream) updateFramesLocked() {
	if len(s.pcm) < whisperFrameLen {
		return
	}
	availFrames := (len(s.pcm)-whisperFrameLen)/whisperFrameHop + 1
	if availFrames <= len(s.frames) || len(s.sumSq) < availFrames*2+4 {
		return
	}
	for fi := len(s.frames); fi < availFrames; fi++ {
		e := s.sumSq[fi*2+5] - s.sumSq[fi*2]
		if e > s.peakE {
			s.peakE = e
		}
		feat := whisperFrameFeature{energy: e}
		if e >= whisperMinFrameEnergy && e >= s.peakE*(whisperPeakRatio*whisperPeakRatio) {
			f := s.pcm[fi*whisperFrameHop : fi*whisperFrameHop+whisperFrameLen]
			feat.zcr, feat.corr, feat.r1 = computeWhisperFrame(f, &s.frameBuf)
			feat.computed = true
		}
		s.frames = append(s.frames, feat)
	}
}

// SnapshotMetrics evaluates whisper metrics on all complete CRC-verified pages
// decoded so far (used by speculative Pre-TTS before EndOfUtt).
func (s *whisperStream) SnapshotMetrics() (whisperMetrics, bool) {
	m, _, ok := s.SnapshotMetricsWithDiag()
	return m, ok
}

// DrainPCMMS decodes any remaining queued Ogg pages and returns the total
// decoded PCM duration in milliseconds (ok=false if stream failed or incomplete).
func (s *whisperStream) DrainPCMMS() (int, bool) {
	s.decMu.Lock()
	defer s.decMu.Unlock()
	s.drainLocked()
	if s.failed != nil || s.headers < 3 {
		return 0, false
	}
	return len(s.pcm) * 1000 / 16000, true
}

// ActiveSpeechFrames drains queued Ogg pages and returns the count of active
// speech frames (10ms hop each) above the utterance's peak*0.2 energy gate.
func (s *whisperStream) ActiveSpeechFrames() int {
	s.decMu.Lock()
	defer s.decMu.Unlock()
	s.drainLocked()
	return s.activeSpeechFramesLocked(0)
}

// ActiveSpeechFramesSince drains queued Ogg pages and returns both the total
// active speech frames and the active speech frames arriving at or after
// startFrame (trailing EPD silence adds 0 active speech frames).
func (s *whisperStream) ActiveSpeechFramesSince(startFrame int) (totalActive, newActive int, ok bool) {
	s.decMu.Lock()
	defer s.decMu.Unlock()
	s.drainLocked()
	if s.failed != nil || s.headers < 3 {
		return 0, 0, false
	}
	totalActive = s.activeSpeechFramesLocked(0)
	if startFrame < 0 {
		startFrame = 0
	}
	newActive = s.activeSpeechFramesLocked(startFrame)
	return totalActive, newActive, true
}

func (s *whisperStream) activeSpeechFramesLocked(startFrame int) int {
	if s.failed != nil || s.headers < 3 || len(s.frames) == 0 {
		return 0
	}
	if math.Sqrt(s.peakE/whisperFrameLen) < 1e-5 {
		return 0
	}
	threshE := s.peakE * (whisperPeakRatio * whisperPeakRatio)
	count := 0
	for fi := startFrame; fi < len(s.frames); fi++ {
		if s.frames[fi].energy >= threshE {
			count++
		}
	}
	return count
}

func (s *whisperStream) SnapshotMetricsWithDiag() (whisperMetrics, whisperDiag, bool) {
	s.decMu.Lock()
	s.drainLocked()
	if s.failed != nil || s.headers < 3 || len(s.pcm) < 16000/2 {
		s.decMu.Unlock()
		return whisperMetrics{}, whisperDiag{}, false
	}
	// s.pcm and s.frames are append-only; subslicing to current len lets
	// final median/threshold selection run outside s.decMu with zero races.
	pcmSnap := s.pcm[:len(s.pcm):len(s.pcm)]
	framesSnap := s.frames[:len(s.frames):len(s.frames)]
	peakSnap := s.peakE
	lastStreamStart := s.lastStreamStart
	d := whisperDiag{
		Streams: s.streams,
		Frames:  len(framesSnap),
		PCMMS:   len(pcmSnap) * 1000 / 16000,
	}
	s.decMu.Unlock()
	if d.Streams >= 2 && lastStreamStart > 0 && len(pcmSnap)-lastStreamStart >= 16000/2 {
		d.Tail = computeTailWhisperMetrics(pcmSnap, framesSnap, lastStreamStart)
	}
	return whisperMetricsFromFrames(pcmSnap, framesSnap, peakSnap), d, true
}

// Finish drains any remaining queued bytes, validates exact Ogg EOF parity
// with decodeWhisperOpus, and computes exact full-utterance whisper metrics.
func (s *whisperStream) Finish() (whisperMetrics, error) {
	m, _, err := s.FinishWithDiag()
	return m, err
}

func (s *whisperStream) FinishWithDiag() (whisperMetrics, whisperDiag, error) {
	return s.FinishWithTiming(nil, "")
}

func (s *whisperStream) FinishWithTiming(timing *speechTiming, tag string) (whisperMetrics, whisperDiag, error) {
	s.decMu.Lock()
	s.drainLocked()
	if s.failed != nil {
		err := s.failed
		s.decMu.Unlock()
		return whisperMetrics{}, whisperDiag{}, err
	}
	if !s.capped {
		if len(s.raw) != 0 || len(s.packet) != 0 {
			s.decMu.Unlock()
			return whisperMetrics{}, whisperDiag{}, errors.New("truncated ogg stream")
		}
		if s.headers < 3 {
			s.decMu.Unlock()
			return whisperMetrics{}, whisperDiag{}, errors.New("no audio")
		}
	}
	pcmSnap := s.pcm[:len(s.pcm):len(s.pcm)]
	framesSnap := s.frames[:len(s.frames):len(s.frames)]
	peakSnap := s.peakE
	lastStreamStart := s.lastStreamStart
	totalIn := s.totalIn
	pageEnds := s.pageEnds
	d := whisperDiag{
		Streams: s.streams,
		Frames:  len(framesSnap),
		PCMMS:   len(pcmSnap) * 1000 / 16000,
	}
	s.decMu.Unlock()
	if timing != nil && !timing.final.IsZero() {
		for _, pe := range pageEnds {
			timing.pageDone(pe.end, pe.samples)
		}
		timing.report(tag, pcmSnap, totalIn)
	}
	if d.Streams >= 2 && lastStreamStart > 0 && len(pcmSnap)-lastStreamStart >= 16000/2 {
		d.Tail = computeTailWhisperMetrics(pcmSnap, framesSnap, lastStreamStart)
	}
	return whisperMetricsFromFrames(pcmSnap, framesSnap, peakSnap), d, nil
}

func computeTailWhisperMetrics(pcm []float32, frames []whisperFrameFeature, lastStreamStart int) whisperMetrics {
	tailStart := (lastStreamStart + whisperFrameHop - 1) / whisperFrameHop
	if tailStart < 0 || tailStart >= len(frames) {
		return whisperMetrics{}
	}
	tailPeakE := 0.0
	for fi := tailStart; fi < len(frames); fi++ {
		if frames[fi].energy > tailPeakE {
			tailPeakE = frames[fi].energy
		}
	}
	return whisperMetricsFromFramesAt(pcm, frames, tailStart, tailPeakE)
}

func dotFloat32(x, y []float32) float32 {
	n := len(x)
	if n == 0 {
		return 0
	}
	_ = y[n-1]
	var c0, c1, c2, c3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		c0 += x[i] * y[i]
		c1 += x[i+1] * y[i+1]
		c2 += x[i+2] * y[i+2]
		c3 += x[i+3] * y[i+3]
	}
	sum := (c0 + c1) + (c2 + c3)
	for ; i < n; i++ {
		sum += x[i] * y[i]
	}
	return sum
}

// maxAutocorrLag returns the exact normalized autocorrelation peak and its lag
// across every integer lag in [minLag, maxLag] (step 1, both even and odd lags).
func maxAutocorrLag(a *[whisperFrameLen]float32, den float32, minLag, maxLag int) (float64, int) {
	if den <= 0 {
		return 0, 0
	}
	var bestC float32
	bestLag := 0
	lag := minLag
	for ; lag+3 <= maxLag && lag+3 < whisperFrameLen; lag += 4 {
		// Evaluate 4 consecutive lags (even and odd, step 1) in one pass,
		// reusing each loaded sample across 4 independent accumulators.
		c0 := a[lag]*a[0] + a[lag+1]*a[1] + a[lag+2]*a[2]
		c1 := a[lag+1]*a[0] + a[lag+2]*a[1]
		c2 := a[lag+2] * a[0]
		var c3 float32
		s := a[lag+3:]
		b0 := a[3 : whisperFrameLen-lag]
		b1 := a[2 : whisperFrameLen-lag-1]
		b2 := a[1 : whisperFrameLen-lag-2]
		b3 := a[0 : whisperFrameLen-lag-3]
		_ = b0[len(s)-1]
		_ = b1[len(s)-1]
		_ = b2[len(s)-1]
		_ = b3[len(s)-1]
		for i, x := range s {
			c0 += x * b0[i]
			c1 += x * b1[i]
			c2 += x * b2[i]
			c3 += x * b3[i]
		}
		if c0 > bestC {
			bestC, bestLag = c0, lag
		}
		if c1 > bestC {
			bestC, bestLag = c1, lag+1
		}
		if c2 > bestC {
			bestC, bestLag = c2, lag+2
		}
		if c3 > bestC {
			bestC, bestLag = c3, lag+3
		}
	}
	for ; lag <= maxLag; lag++ {
		c := dotFloat32(a[lag:], a[:whisperFrameLen-lag])
		if c > bestC {
			bestC, bestLag = c, lag
		}
	}
	return float64(bestC) / float64(den), bestLag
}

func acousticWhisper(pcm []float32) whisperMetrics {
	var m whisperMetrics
	if len(pcm) < 16000/2 {
		return m
	}
	numFrames := (len(pcm)-whisperFrameLen)/whisperFrameHop + 1
	if numFrames <= 0 {
		return m
	}
	// Build an O(1) prefix-sum table of squared signal energy on 80-sample blocks
	// (gcd(400, 160) = 80), avoiding 2.5x redundant squaring across overlapping
	// frames and keeping float64 accumulation to prevent cancellation.
	numBlocks := len(pcm) / whisperEnergyBlock
	var sumSqStack [1024]float64
	var sumSq []float64
	if numBlocks+1 <= len(sumSqStack) {
		sumSq = sumSqStack[:numBlocks+1]
	} else {
		sumSq = make([]float64, numBlocks+1)
	}
	var acc float64
	for b := range numBlocks {
		blk := pcm[b*whisperEnergyBlock : (b+1)*whisperEnergyBlock]
		var s0, s1, s2, s3 float32
		for i := 0; i < whisperEnergyBlock; i += 4 {
			v0, v1, v2, v3 := blk[i], blk[i+1], blk[i+2], blk[i+3]
			s0 += v0 * v0
			s1 += v1 * v1
			s2 += v2 * v2
			s3 += v3 * v3
		}
		acc += float64(s0+s1) + float64(s2+s3)
		sumSq[b+1] = acc
	}
	return acousticWhisperWithSumSq(pcm, sumSq)
}

func computeWhisperFrame(f []float32, a *[whisperFrameLen]float32) (zcr, corr, r1 float64) {
	mean := f[0]
	z := 0
	prevGe := f[0] >= 0
	for i := 1; i < whisperFrameLen; i++ {
		v := f[i]
		mean += v
		ge := v >= 0
		if ge != prevGe {
			z++
			prevGe = ge
		}
	}
	mean /= whisperFrameLen
	var d0, d1, d2, d3 float32
	for i := 0; i < whisperFrameLen; i += 4 {
		x0 := f[i] - mean
		x1 := f[i+1] - mean
		x2 := f[i+2] - mean
		x3 := f[i+3] - mean
		a[i], a[i+1], a[i+2], a[i+3] = x0, x1, x2, x3
		d0 += x0 * x0
		d1 += x1 * x1
		d2 += x2 * x2
		d3 += x3 * x3
	}
	den := (d0 + d1) + (d2 + d3)
	best, _ := maxAutocorrLag(a, den, whisperMinLag, whisperMaxLag)
	if den > 0 {
		r1 = float64(dotFloat32(a[1:], a[:whisperFrameLen-1])) / float64(den)
	}
	return float64(z) / whisperFrameLen, best, r1
}

func whisperMetricsFromFrames(pcm []float32, frames []whisperFrameFeature, peakE float64) whisperMetrics {
	return whisperMetricsFromFramesAt(pcm, frames, 0, peakE)
}

func whisperMetricsFromFramesAt(pcm []float32, frames []whisperFrameFeature, startFrame int, peakE float64) whisperMetrics {
	var m whisperMetrics
	if startFrame < 0 || startFrame >= len(frames) {
		return m
	}
	if len(pcm)-startFrame*whisperFrameHop < 16000/2 {
		return m
	}
	if math.Sqrt(peakE/whisperFrameLen) < 1e-5 {
		return m
	}
	sub := frames[startFrame:]
	m.TotalFrames = len(sub)
	threshE := peakE * (whisperPeakRatio * whisperPeakRatio)
	var eStack [512]float64
	energies := eStack[:0]
	if len(sub) > len(eStack) {
		energies = make([]float64, 0, len(sub))
	}
	for _, feat := range sub {
		energies = append(energies, feat.energy)
	}
	noise05, _, robustPeak98, snrDB, lowContrast := energyEnvelopeStats(energies)
	m.LowContrast = lowContrast
	m.SNRDB = snrDB
	if !lowContrast {
		// Robust p98 peak prevents a single 25ms click/pop from starving active
		// whisper frames, while noise05*4 strips steady room/appliance hum.
		if robustPeak98 > 0 {
			threshE = robustPeak98 * (whisperPeakRatio * whisperPeakRatio)
		}
		if noise05*whisperNoiseGateFactor > threshE {
			threshE = noise05 * whisperNoiseGateFactor
		}
	}
	var zcrStack [512]float64
	var corrStack [512]float64
	var r1Stack [512]float64
	zcrs := zcrStack[:0]
	corrs := corrStack[:0]
	r1s := r1Stack[:0]
	if len(sub) > len(zcrStack) {
		zcrs = make([]float64, 0, len(sub))
		corrs = make([]float64, 0, len(sub))
		r1s = make([]float64, 0, len(sub))
	}
	voiced := 0
	voicedStrong := 0
	curRun := 0
	maxRun := 0
	var a [whisperFrameLen]float32
	for i, feat := range sub {
		if feat.energy < threshE {
			curRun = 0
			continue
		}
		zcr, corr, r1 := feat.zcr, feat.corr, feat.r1
		if !feat.computed {
			fi := startFrame + i
			f := pcm[fi*whisperFrameHop : fi*whisperFrameHop+whisperFrameLen]
			zcr, corr, r1 = computeWhisperFrame(f, &a)
		}
		zcrs = append(zcrs, zcr)
		corrs = append(corrs, corr)
		r1s = append(r1s, r1)
		if corr > .45 {
			voiced++
		}
		if corr > whisperStrongVoicedCorr {
			voicedStrong++
		}
		if corr > whisperRunVoicedCorr {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	m.Active = len(zcrs)
	m.VoicedStrong = voicedStrong
	m.MaxVoicedRun = maxRun
	if m.TotalFrames > 0 {
		m.ActiveRatio = float64(m.Active) / float64(m.TotalFrames)
	}
	if m.Active < whisperMinActive {
		return m
	}
	slices.Sort(zcrs)
	slices.Sort(corrs)
	slices.Sort(r1s)
	m.ZCR = zcrs[len(zcrs)/2]
	m.Periodicity = corrs[len(corrs)/2]
	m.MedianR1 = r1s[len(r1s)/2]
	m.Voiced = float64(voiced) / float64(m.Active)
	m.Whisper = m.ZCR > .22 && m.Periodicity < .30 && m.Voiced < .18
	return m
}

func acousticWhisperWithSumSq(pcm []float32, sumSq []float64) whisperMetrics {
	var m whisperMetrics
	if len(pcm) < 16000/2 {
		return m
	}
	numFrames := (len(pcm)-whisperFrameLen)/whisperFrameHop + 1
	if numFrames <= 0 || len(sumSq) < numFrames*2+4 {
		return m
	}
	peakE := 0.0
	for fi := range numFrames {
		e := sumSq[fi*2+5] - sumSq[fi*2]
		if e > peakE {
			peakE = e
		}
	}
	if math.Sqrt(peakE/whisperFrameLen) < 1e-5 {
		return m
	}
	m.TotalFrames = numFrames
	// Exact global peak-relative energy gate (rms >= peak*0.2 <=> e >= peakE*0.04).
	threshE := peakE * (whisperPeakRatio * whisperPeakRatio)
	var eStack [512]float64
	energies := eStack[:0]
	if numFrames > len(eStack) {
		energies = make([]float64, 0, numFrames)
	}
	for fi := range numFrames {
		energies = append(energies, sumSq[fi*2+5]-sumSq[fi*2])
	}
	noise05, _, robustPeak98, snrDB, lowContrast := energyEnvelopeStats(energies)
	m.LowContrast = lowContrast
	m.SNRDB = snrDB
	if !lowContrast {
		if robustPeak98 > 0 {
			threshE = robustPeak98 * (whisperPeakRatio * whisperPeakRatio)
		}
		if noise05*whisperNoiseGateFactor > threshE {
			threshE = noise05 * whisperNoiseGateFactor
		}
	}
	var zcrStack [512]float64
	var corrStack [512]float64
	var r1Stack [512]float64
	zcrs := zcrStack[:0]
	corrs := corrStack[:0]
	r1s := r1Stack[:0]
	if numFrames > len(zcrStack) {
		zcrs = make([]float64, 0, numFrames)
		corrs = make([]float64, 0, numFrames)
		r1s = make([]float64, 0, numFrames)
	}
	voiced := 0
	voicedStrong := 0
	curRun := 0
	maxRun := 0
	var a [whisperFrameLen]float32
	for fi := range numFrames {
		e := sumSq[fi*2+5] - sumSq[fi*2]
		if e < threshE {
			curRun = 0
			continue
		}
		f := pcm[fi*whisperFrameHop : fi*whisperFrameHop+whisperFrameLen]
		zcr, best, r1 := computeWhisperFrame(f, &a)
		zcrs = append(zcrs, zcr)
		corrs = append(corrs, best)
		r1s = append(r1s, r1)
		if best > .45 {
			voiced++
		}
		if best > whisperStrongVoicedCorr {
			voicedStrong++
		}
		if best > whisperRunVoicedCorr {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	m.Active = len(zcrs)
	m.VoicedStrong = voicedStrong
	m.MaxVoicedRun = maxRun
	if m.TotalFrames > 0 {
		m.ActiveRatio = float64(m.Active) / float64(m.TotalFrames)
	}
	if m.Active < whisperMinActive {
		return m
	}
	slices.Sort(zcrs)
	slices.Sort(corrs)
	slices.Sort(r1s)
	m.ZCR = zcrs[len(zcrs)/2]
	m.Periodicity = corrs[len(corrs)/2]
	m.MedianR1 = r1s[len(r1s)/2]
	m.Voiced = float64(voiced) / float64(m.Active)
	m.Whisper = m.ZCR > .22 && m.Periodicity < .30 && m.Voiced < .18
	return m
}
