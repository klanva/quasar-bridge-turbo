package bridge

import (
	"context"
	"regexp"
	"strings"

	response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_response"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
	deferred "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/streaming"
	"github.com/skrashevich/quasar-bridge/internal/playback"
	"google.golang.org/protobuf/encoding/protowire"
)

var reCloudBracketTag = regexp.MustCompile(`<\[[^\]]*\]>`)

func cleanCloudDialogueText(text string) string {
	if strings.ContainsAny(text, "<+") {
		text = getTTSMarkup().ReplaceAllString(text, "$1")
		text = reCloudBracketTag.ReplaceAllString(text, " ")
	}
	return strings.Join(strings.Fields(text), " ")
}

func (n *Native) captureDelivered(p *nativeRequest, text string, final, action, local bool) {
	recorder, ok := n.resolver.(interface {
		RecordDelivered(context.Context, string, string, bool, bool)
	})
	if !ok {
		return
	}
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.local != local {
		n.mu.Unlock()
		return
	}
	question, ctx := p.text, p.ctx
	recordCloud := !local && final && !p.isText && p.route == "yandex" && !p.cloudRecorded && strings.TrimSpace(text) != ""
	if recordCloud {
		p.cloudRecorded = true
	}
	action = action || (p.route != "" && p.route != "llm" && p.route != "yandex")
	n.mu.Unlock()
	recorder.RecordDelivered(ctx, question, text, final, action)
	if recordCloud && strings.TrimSpace(question) != "" {
		if cloudRec, ok := n.resolver.(interface {
			RecordCloudTurn(context.Context, string, string)
		}); ok && playback.Command(question) == "" && mediaVolumeAction(question) == "" {
			if clean := cleanCloudDialogueText(text); clean != "" {
				cloudRec.RecordCloudTurn(ctx, question, clean)
			}
		}
	}
}
func cloudResponseText(r *response.TAliceResponseProto) string {
	if text := r.GetVoiceResponse().GetOutputSpeech().GetText(); text != "" {
		return text
	}
	var text []string
	for _, c := range r.GetResponse().GetCards() {
		if c.GetText() != "" {
			text = append(text, c.GetText())
		}
	}
	return strings.Join(text, " ")
}
func (n *Native) captureCloud(p *nativeRequest, e *server.TServerMessage_TEvent) {
	if r := e.GetAliceResponse(); r != nil {
		n.captureDelivered(p, cloudResponseText(r), !r.GetResponse().GetIsStreaming(), !canReplaceResponse(r), false)
	}
	if r := e.GetDeferredAliceResponse(); r != nil {
		base := r.GetBaseResponse()
		if base == nil {
			return
		}
		text := base.GetText()
		if text == "" {
			text = deferredResponseSpeech(base)
		}
		action := false
		for _, d := range base.GetDirectives() {
			if d.GetType() != "client_action" || d.GetName() != "tts_play_placeholder" {
				action = true
			}
		}
		n.captureDelivered(p, text, r.GetIsLast(), action, false)
	}
}

// Older Station SDKs carry spoken deltas in reserved field 2 (Voice).
func deferredResponseSpeech(base *deferred.TDeferedAliceResponseProto_TBaseResponse) string {
	if base == nil {
		return ""
	}
	unknown := base.ProtoReflect().GetUnknown()
	for len(unknown) > 0 {
		num, typ, size := protowire.ConsumeTag(unknown)
		if size < 0 {
			break
		}
		unknown = unknown[size:]
		if num == 2 && typ == protowire.BytesType {
			value, n := protowire.ConsumeString(unknown)
			if n > 0 {
				return value
			}
			break
		}
		size = protowire.ConsumeFieldValue(num, typ, unknown)
		if size < 0 {
			break
		}
		unknown = unknown[size:]
	}
	return ""
}
