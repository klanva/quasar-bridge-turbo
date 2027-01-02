package bridge

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// progress starts only after the executor is known. Stop joins the pump so no
// partial can race with the final answer or continue after cancellation.
func (n *Native) progress(p *nativeRequest) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	n.wg.Go(func() {
		defer close(done)
		timer := time.NewTimer(n.ProgressAfter)
		defer timer.Stop()
		select {
		case <-stop:
			return
		case <-p.ctx.Done():
			return
		case <-timer.C:
		}
		n.mu.Lock()
		if p.canceled || p.streaming || p.ctx.Err() != nil {
			n.mu.Unlock()
			return
		}
		p.local = true
		p.streaming = true
		p.responseID = newID()
		p.ttsID = newID()
		p.progressTTS = p.ttsID
		p.ttsInFlight = true
		ready := make(chan struct{})
		p.streamReady = ready
		p.progressAudioDone = make(chan struct{})
		n.tts[p.ttsID] = p
		n.mu.Unlock()
		readyClosed := false
		closeReady := func() {
			if !readyClosed {
				readyClosed = true
				close(ready)
			}
		}
		defer closeReady()
		if p.gated {
			if n.sendCancel(p.ctx, p.id) != nil {
				p.cancel()
				return
			}
		} else {
			if n.ack(p) != nil {
				p.cancel()
				return
			}
		}
		if n.beginDeferred(p, closeReady) != nil {
			p.cancel()
			return
		}
		slog.Info("native_progress_started", "request", requestTag(p.id))
		interval := n.ProgressInterval
		if interval <= 0 {
			interval = 4 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				if err := n.deferredPart(p, "", "", false); err != nil {
					p.cancel()
					return
				}
			}
		}
	})
	var stopOnce sync.Once
	cancelSignal := func() { stopOnce.Do(func() { close(stop) }) }
	n.mu.Lock()
	p.stopProgress = cancelSignal
	n.mu.Unlock()
	return func() { cancelSignal(); <-done }
}
func (p *nativeRequest) applicationID() string {
	if p.requestID != "" {
		return p.requestID
	}
	return p.id
}
func (n *Native) closeProgressAudioDoneLocked(p *nativeRequest) {
	if p.progressAudioDone != nil && !p.progressAudioClosed {
		p.progressAudioClosed = true
		close(p.progressAudioDone)
	}
}

func (n *Native) beginDeferred(p *nativeRequest, closeReady func()) error {
	if err := n.sendDeferredStart(p); err != nil {
		return err
	}
	if err := n.deferredPart(p, "", "", false); err != nil {
		return err
	}
	if closeReady != nil {
		closeReady()
	}
	if primer := n.getOpusPrimer(); primer != nil {
		return n.primeDeferredLocal(p, primer)
	}
	// Cold first turn: obtain the provider's actual Opus headers; its speech payload is discarded.
	return n.synthesize(p, "а")
}

// primeDeferredLocal opens the Station's Ogg Opus stream locally in <1ms (0 WAN RTT)
// using the OpusHead/OpusTags template captured from a prior Yandex TTS response.
func (n *Native) primeDeferredLocal(p *nativeRequest, primer *cachedOpusPrimer) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil {
		n.mu.Unlock()
		return context.Canceled
	}
	streamID := nextSyntheticCueStreamID()
	speak := proto.Clone(primer.speak).(*server.TServerMessage)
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
		return err
	}
	if p.progressTTS != "" {
		delete(n.tts, p.progressTTS)
		if p.ttsID == p.progressTTS {
			p.ttsID = ""
		}
		p.progressTTS = ""
	}
	p.audioStream = streamID
	p.audioStarted = true
	p.audioOpenedAt = time.Now()
	p.audioIsProgress = true
	p.ttsInFlight = false
	musicPlaying := p.musicPlaying
	n.mu.Unlock()

	// p.audio is owned by n.serverMu; construct Ogg header + initial silence
	// outside n.mu: 140ms (20ms + 3×40ms) when ALSA dmix is already warm with
	// music, or full 220ms (20ms + 5×40ms) when cold/idle so first syllable never clips.
	p.audio.next()
	p.audio.source.discardAudio = false
	outAudio, err := p.audio.feed(primer.rawPages)
	if err != nil {
		return err
	}
	if err := p.audio.endSource(); err != nil {
		return err
	}
	outAudio = append(outAudio, p.audio.flushPending(0, 0)...)
	initBursts := 5
	if musicPlaying {
		initBursts = 3
	}
	for range initBursts {
		outAudio = append(outAudio, p.audio.silence()...)
	}

	if err := n.downForTurn(p.ctx, websocket.MessageBinary, speakBytes); err != nil {
		return err
	}
	if len(outAudio) > 0 {
		if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, outAudio)); err != nil {
			return err
		}
	}

	var armID, armText string
	var armWhisper bool
	var nextSpliced []byte
	n.mu.Lock()
	if !p.canceled && p.ctx.Err() == nil {
		if p.nextTTSID != "" {
			// Early streaming raced in during the <0.2ms local primer window; promote nextTTSID immediately.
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
			p.audioIsProgress = false
			if !wasClosed {
				p.ttsID = promotedID
				p.ttsInFlight = true
				if wasReady {
					p.ttsSpeakID = promotedID
				} else {
					armID, armText, armWhisper = promotedID, promotedText, p.inputWhisper
					if !p.audioWaiting {
						p.audioWaiting = true
						n.waitAudio(p)
					}
				}
			}
			n.closeProgressAudioDoneLocked(p)
			n.mu.Unlock()
			if len(nextBuf) > 0 {
				p.audio.next()
				p.audio.source.discardAudio = false
				for _, raw := range nextBuf {
					chunkOut, feedErr := p.audio.feed(raw)
					if feedErr != nil {
						return feedErr
					}
					nextSpliced = append(nextSpliced, chunkOut...)
				}
				if wasClosed {
					if err := p.audio.endSource(); err != nil {
						return err
					}
					nextSpliced = append(nextSpliced, p.audio.flushPending(0, 0)...)
				}
			}
			if len(nextSpliced) > 0 {
				if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, nextSpliced)); err != nil {
					return err
				}
			}
			if armID != "" {
				n.armTTSWatchdog(p, armID, armText, armWhisper)
			}
			slog.Info("native_progress_local_primer", "request", p.reqTag(), "stream", streamID)
			return nil
		}
		if !p.audioWaiting && !p.ttsInFlight {
			p.audioWaiting = true
			n.waitAudio(p)
		}
	}
	n.closeProgressAudioDoneLocked(p)
	n.mu.Unlock()
	slog.Info("native_progress_local_primer", "request", p.reqTag(), "stream", streamID)
	return nil
}
func (n *Native) sendDeferredStart(p *nativeRequest) error {
	n.mu.Lock()
	if n.listenTurn != p || p.ctx.Err() != nil {
		n.mu.Unlock()
		return context.Canceled
	}
	bareWake := n.bareWakeListenLocked(p)
	shouldListen := (n.ShouldListen || bareWake) && (p.listenOnStreamStart || bareWake) && !p.silentPlaybackLocked() && (bareWake || !(n.skipListenOnMusicEnabled() && p.musicPlaying)) && reply.ListeningAllowed(p.ctx)
	responseID := p.responseID
	n.mu.Unlock()

	r := &response.TAliceResponseProto{
		Header: &response.TAliceResponseProto_THeader{
			RequestId:      new(p.applicationID()),
			ResponseId:     new(responseID),
			DialogId:       new(p.dialogID),
			SequenceNumber: new(p.sequenceNumber),
		},
		VoiceResponse: &response.TAliceResponseProto_TVoiceResponse{
			HasVoiceResponse: true,
			OutputSpeech:     &response.TAliceResponseProto_TVoiceResponse_TOutputSpeech{Text: new("")},
			ShouldListen:     shouldListen,
		},
		Response: &response.TAliceResponseProto_TResponse{
			IsStreaming: true,
			Directives:  []*directive.TDirective{{Type: "client_action", Name: "tts_play_placeholder"}},
		},
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_AliceResponse{AliceResponse: r}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	if shouldListen {
		n.mu.Lock()
		if n.listenTurn == p && !p.canceled && p.ctx.Err() == nil {
			n.stopListenAbort = context.AfterFunc(p.ctx, func() {
				n.mu.Lock()
				abortBytes := n.prepareAbortListenLocked(p)
				n.mu.Unlock()
				n.sendAbortListen(p, abortBytes)
			})
		}
		n.mu.Unlock()
	}
	return nil
}
func (n *Native) deferredPart(p *nativeRequest, text, voice string, last bool) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	base := &deferred.TDeferedAliceResponseProto_TBaseResponse{}
	if last {
		silentPlayback := n.hasSilentPlayback(p)
		bareWake := n.bareWakeListen(p)
		suppressMusicListen := !bareWake && n.skipListenOnMusicEnabled() && p.musicPlaying && !endsWithQuestion(text)
		base.ShouldListen = (n.ShouldListen || bareWake) && !silentPlayback && !suppressMusicListen && reply.ListeningAllowed(p.ctx)
		if silentPlayback {
			voice = ""
		}
		base.Directives = n.takeSound(p)
	}
	if text != "" {
		base.Text = new(text)
	}
	if err := n.writeDeferredPart(p, base, voice, last); err != nil {
		return err
	}
	if last && p.soundRequest != nil && (p.soundRequest.URL != "" || p.soundRequest.Command != "") && len(base.Directives) > 0 {
		n.notify(p, "media.changed")
	}
	n.captureDelivered(p, text, last, p.afterSpeech || len(base.Directives) > 0, true)
	return nil
}
func (n *Native) writeDeferredPart(p *nativeRequest, base *deferred.TDeferedAliceResponseProto_TBaseResponse, voice string, last bool) error {
	partNum := p.partial.Add(1)
	// Older Station SDKs still consume reserved field 2 (Voice), separately
	// from Text. Observed cloud responses send speech deltas here.
	unknown := protowire.AppendTag(nil, 2, protowire.BytesType)
	unknown = protowire.AppendString(unknown, voice)
	base.ProtoReflect().SetUnknown(unknown)
	r := &deferred.TDeferedAliceResponseProto{RequestId: p.applicationID(), ResponsePartialNum: partNum, IsLast: last, TDeferredResponse: &deferred.TDeferedAliceResponseProto_BaseResponse{BaseResponse: base}}
	m := &server.TServerMessage{Message: &server.TServerMessage_Event{Event: &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.id}, Event: &server.TServerMessage_TEvent_DeferredAliceResponse{DeferredAliceResponse: r}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.downForTurn(p.ctx, websocket.MessageBinary, b)
}
func (n *Native) finishDeferred(p *nativeRequest, text, voice, speech string) error {
	select {
	case <-p.ctx.Done():
		return p.ctx.Err()
	case <-p.progressAudioDone:
	}
	silentPlayback := n.hasSilentPlayback(p)
	if silentPlayback || !reply.ListeningAllowed(p.ctx) {
		if err := n.revokeMediaListen(p); err != nil {
			return err
		}
	}
	if silentPlayback {
		if err := n.finishSilentAudio(p); err != nil {
			return err
		}
		return n.deferredPart(p, text, voice, true)
	}
	if p.spokenPrefix != "" && speech == "" {
		if err := n.deferredPart(p, text, voice, true); err != nil {
			return err
		}
		return n.finishSilentAudio(p)
	}
	n.mu.Lock()
	if p.earlyAudio {
		delete(n.tts, p.ttsID)
		p.earlyAudio = false
	}
	p.ttsID = newID()
	n.tts[p.ttsID] = p
	n.mu.Unlock()
	if err := n.deferredPart(p, text, voice, !p.afterSpeech); err != nil {
		return err
	}
	return n.synthesize(p, speech)
}

// Content audio must start after the silent Dialog player releases its focus.
func (n *Native) finishSilentAudio(p *nativeRequest) error {
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	p.audioWaiting = false
	p.audioWaitGen++
	streamID := p.audioStream
	n.mu.Unlock()
	end := p.audio.finishSilence()
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, end)); err != nil {
		return err
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{MessageId: p.id, StreamId: int64(streamID), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.downForTurn(p.ctx, websocket.MessageBinary, b)
}

// Called under n.mu after the first synthesized segment closes. Keep the audio
// alive through final TTS synthesis, until its TtsSpeak starts the next segment.
func (n *Native) waitAudio(p *nativeRequest) {
	n.waitAudioAfter(p, 0)
}

// keepaliveDelay computes how long we can wait before pumping silence frames
// without risking a GStreamer appsrc underrun on short cues or short first
// sentences, while keeping inter-sentence transitions gap-free when enough
// audio is already buffered in the speaker.
func keepaliveDelay(sentAudio time.Duration, startedAt time.Time, maxDelay time.Duration) time.Duration {
	remaining := sentAudio
	if !startedAt.IsZero() {
		if elapsed := time.Since(startedAt); elapsed > 0 {
			remaining -= elapsed
		}
	}
	// Reserve 250ms (100ms ticker interval + 150ms GStreamer/ALSA jitter buffer).
	delay := remaining - 250*time.Millisecond
	if delay <= 0 {
		return 0
	}
	if maxDelay > 0 && delay > maxDelay {
		return maxDelay
	}
	return delay
}

// waitAudioAfter must be called under n.mu. A monotonic generation token
// prevents stale initialDelay timers from stacking concurrent silence pumps.
// When p.audioOpenedAt (or first speech timestamp) is recorded, silence pacing
// is anchored to wall-clock time with a +140ms positive lead in 40ms bursts so
// Cortex-A53 timer jitter never underruns GStreamer/alsasink while minimizing
// dead silence queued ahead of word #1.
func (n *Native) waitAudioAfter(p *nativeRequest, initialDelay time.Duration) {
	p.audioWaitGen++
	gen := p.audioWaitGen
	n.wg.Go(func() {
		if initialDelay > 0 {
			timer := time.NewTimer(initialDelay)
			defer timer.Stop()
			select {
			case <-p.ctx.Done():
				return
			case <-timer.C:
			}
		}
		ticker := time.NewTicker(60 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				n.serverMu.Lock()
				n.mu.Lock()
				if p.canceled || !p.audioWaiting || p.audioWaitGen != gen {
					n.mu.Unlock()
					n.serverMu.Unlock()
					return
				}
				audioStream := p.audioStream
				openedAt := p.audioClockStart()
				n.mu.Unlock()

				bursts := 1
				if !openedAt.IsZero() {
					const leadBuffer = 140 * time.Millisecond
					const burstDur = 40 * time.Millisecond
					target := time.Since(openedAt) + leadBuffer
					deficit := target - p.audio.duration()
					if deficit <= 0 {
						n.serverMu.Unlock()
						continue
					}
					bursts = int((deficit + burstDur - time.Millisecond) / burstDur)
					if bursts > 6 {
						bursts = 6
					}
				}
				var err error
				for range bursts {
					b := p.audio.silenceWithPrefix(audioStream)
					if err = n.downForTurn(p.ctx, websocket.MessageBinary, b); err != nil {
						break
					}
				}
				n.serverMu.Unlock()
				if err != nil {
					p.cancel()
					return
				}
			}
		}
	})
}
