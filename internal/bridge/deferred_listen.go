package bridge

import (
	"log/slog"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	directive "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/directives"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	"github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/push"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	endpoint "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/endpoint"
)

// Both the initial envelope and later streaming parts may ask the SDK
// to reopen the microphone. Preserve all text, directives and unknown fields.
func suppressCloudListen(e *server.TServerMessage_TEvent) bool {
	if v := e.GetAliceResponse().GetVoiceResponse(); v.GetShouldListen() {
		v.ShouldListen = false
		return true
	}
	if b := e.GetDeferredAliceResponse().GetBaseResponse(); b.GetShouldListen() {
		b.ShouldListen = false
		return true
	}
	return false
}

func invalidateAutoListen() *directive.TDirective {
	return &directive.TDirective{Type: "client_action", Name: "invalidate_auto_listen_directive",
		DirectiveType: endpoint.TCapability_InvalidateAutoListenDirectiveType, IsParallel: true,
		PayloadType: &directive.TDirective_PayloadRaw{PayloadRaw: []byte{}}}
}

func (n *Native) disarmListenLocked() {
	if n.stopListenAbort != nil {
		n.stopListenAbort()
		n.stopListenAbort = nil
	}
}

// A media action is known before IsLast: revoke within the existing stream,
// before the silent player closes. As with other delivered actions, don't
// allow this turn to be replayed as an informational question.
func (n *Native) revokeMediaListen(p *nativeRequest) error {
	n.mu.Lock()
	if n.listenTurn != p || n.stopListenAbort == nil {
		n.mu.Unlock()
		return nil
	}
	n.disarmListenLocked()
	n.mu.Unlock()
	base := &deferred.TDeferedAliceResponseProto_TBaseResponse{Directives: []*directive.TDirective{invalidateAutoListen()}}
	if err := n.writeDeferredPart(p, base, "", false); err != nil {
		return err
	}
	n.captureDelivered(p, "", false, true, true)
	return nil
}

// prepareAbortListenLocked disarms follow-up listening under n.mu and marshals
// the independent revocation Push frame so callers can send it via sendAbortListen
// immediately after releasing n.mu (never holding n.mu across n.down).
func (n *Native) prepareAbortListenLocked(p *nativeRequest) []byte {
	if n.listenTurn != p || n.stopListenAbort == nil {
		return nil
	}
	n.disarmListenLocked()
	if n.ctx != nil && n.ctx.Err() != nil {
		return nil
	}
	id := newID()
	ev := &server.TServerMessage_TEvent{Header: &header.TEventHeader{MessageId: id, RefMessageId: p.id},
		Event: &server.TServerMessage_TEvent_Push{Push: &push.TPush{PushIds: []string{id}, Directives: []*directive.TDirective{invalidateAutoListen()}}}}
	b, err := (wire.Frame{Server: &server.TServerMessage{Message: &server.TServerMessage_Event{Event: ev}}, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		slog.Warn("native_listen_revoke_failed", "request", requestTag(p.id))
		return nil
	}
	return b
}

// sendAbortListen transmits a previously prepared revocation Push frame using
// the connection-scoped write context so coder/websocket never closes the shared
// connection on a per-call timeout or turn cancellation.
func (n *Native) sendAbortListen(p *nativeRequest, b []byte) {
	if len(b) == 0 {
		return
	}
	if n.ctx != nil && n.ctx.Err() != nil {
		return
	}
	if err := n.down(n.writeCtx(), websocket.MessageBinary, b); err != nil {
		slog.Warn("native_listen_revoke_failed", "request", requestTag(p.id))
	}
}
