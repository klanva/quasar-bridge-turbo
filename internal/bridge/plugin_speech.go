package bridge

import (
	"context"
	"math/rand/v2"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	speak "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
)

// Reject malformed or incompatible audio before sending any bytes. After a
// stream starts it cannot be retried without speaking the same text twice.
func (n *Native) pluginSpeech(p *nativeRequest, audio []byte) (bool, error) {
	var check oggSpeech
	n.mu.Lock()
	if p.streaming {
		check.head = p.audio.head
	}
	n.mu.Unlock()
	if _, err := check.feed(audio); err != nil || check.endSource() != nil || !check.source.ended {
		return false, nil
	}
	n.serverMu.Lock()
	defer n.serverMu.Unlock()
	n.mu.Lock()
	if p.ctx.Err() != nil || p.canceled || n.tts[p.ttsID] != p || n.listenTurn != p {
		n.mu.Unlock()
		return true, context.Canceled
	}
	// Keep the first bytes distinct from the AAPI envelope marker.
	id := rand.Uint32() | 1<<31
	for n.streams[id] != nil || n.blocked[id] != nil || n.cloudStreams[id] != nil {
		id = rand.Uint32() | 1<<31
	}
	n.mu.Unlock()
	writeCtx := n.writeCtx()
	send := func(msg *server.TServerMessage) error {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		data, err := (wire.Frame{Server: msg, Prefix: []byte("AAPI")}).Marshal()
		if err != nil {
			return err
		}
		return n.server(writeCtx, websocket.MessageBinary, data)
	}
	open := &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: newID(), RefMessageId: p.ttsID, StreamId: new(int64(id))}, Event: &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: &speak.TTtsSpeak{Format: "audio/opus"}}}
	if err := send(&server.TServerMessage{Message: &server.TServerMessage_Event{Event: open}}); err != nil {
		return true, err
	}
	for len(audio) > 0 {
		if err := p.ctx.Err(); err != nil {
			return true, err
		}
		size := min(len(audio), 16<<10)
		frame := frameAudio(id, audio[:size])
		if err := n.server(writeCtx, websocket.MessageBinary, frame); err != nil {
			return true, err
		}
		audio = audio[size:]
	}
	closeFrame := &stream.TStreamControl{MessageId: p.ttsID, StreamId: int64(id), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}}
	return true, send(&server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: closeFrame}})
}

// takeFinishPlaybackLocked detaches the deferred playback directive under n.mu
// so the caller can send the WebSocket frame outside n.mu (never holding n.mu
// across blocking I/O).
func (n *Native) takeFinishPlaybackLocked(p *nativeRequest) *deferred.TDeferedAliceResponseProto_TBaseResponse {
	p.afterSpeech = false
	p.soundSealed = true
	if n.listenTurn != p || p.canceled || p.ctx.Err() != nil || p.soundDirective == nil {
		return nil
	}
	base := &deferred.TDeferedAliceResponseProto_TBaseResponse{Directives: []*soundDirective{p.soundDirective}}
	p.soundDirective = nil
	return base
}

func (n *Native) finishListening(p *nativeRequest) {
	if p.listening {
		p.listening = false
		n.notify(p, "listening.finished")
	}
}
