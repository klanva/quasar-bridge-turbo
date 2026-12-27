package bridge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
)

// Voice UX Contract (a): follow-up listening stays enabled on conversational
// questions, including when music is playing and SkipListenOnMusic is active.
func TestVoiceUXContractFollowUpListeningOnConversationalQuestions(t *testing.T) {
	cases := []struct {
		name              string
		musicPlaying      bool
		skipListenOnMusic bool
		answer            string
		wantListen        bool
	}{
		{
			name:              "idle_conversational_question",
			musicPlaying:      false,
			skipListenOnMusic: true,
			answer:            "Интересный вопрос! Рассказать подробнее?",
			wantListen:        true,
		},
		{
			name:              "music_playing_conversational_question",
			musicPlaying:      true,
			skipListenOnMusic: true,
			answer:            "Готово! Хочешь узнать следующий шаг?",
			wantListen:        true,
		},
		{
			name:              "music_playing_quoted_question",
			musicPlaying:      true,
			skipListenOnMusic: true,
			answer:            "«Продолжим разбор?»",
			wantListen:        true,
		},
		{
			name:              "music_playing_plain_statement_suppresses_listen",
			musicPlaying:      true,
			skipListenOnMusic: true,
			answer:            "Температура кипения воды сто градусов.",
			wantListen:        false,
		},
		{
			name:              "idle_plain_statement_keeps_listen",
			musicPlaying:      false,
			skipListenOnMusic: true,
			answer:            "Температура кипения воды сто градусов.",
			wantListen:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			down := make(chan wire.Frame, 16)
			n := NewNative(
				t.Context(),
				func(context.Context, websocket.MessageType, []byte) error { return nil },
				func(_ context.Context, _ websocket.MessageType, b []byte) error {
					down <- wire.Decode(b, wire.ServerToClient)
					return nil
				},
				nil,
			)
			defer n.Close()
			n.ShouldListen = true
			n.SkipListenOnMusic = tc.skipListenOnMusic

			pctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := &nativeRequest{
				id:           "ux-" + tc.name,
				request:      &request.TAliceRequestProto{Header: &request.TAliceRequestProto_THeader{RequestId: new("req-" + tc.name)}},
				ctx:          pctx,
				cancel:       cancel,
				musicPlaying: tc.musicPlaying,
				ttsID:        newID(),
			}
			if err := n.reply(p, Resolution{Route: "llm", Answer: tc.answer}); err != nil {
				t.Fatal(err)
			}
			for len(down) > 0 {
				frame := <-down
				if resp := frame.Server.GetEvent().GetAliceResponse(); resp != nil {
					if got := resp.GetVoiceResponse().GetShouldListen(); got != tc.wantListen {
						t.Fatalf("ShouldListen = %v, want %v for answer %q", got, tc.wantListen, tc.answer)
					}
					return
				}
			}
			t.Fatal("missing AliceResponse frame")
		})
	}
}

// Voice UX Contract (b): visual-only markdown links and the legacy
// "Ссылка доступна в текстовом ответе." notice are stripped before TTS.
func TestVoiceUXContractStripsVisualLinksAndTextOnlyNoticeBeforeTTS(t *testing.T) {
	const legacyNotice = "Ссылка доступна в текстовом ответе."

	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "markdown_source_citation",
			input: "Курс сегодня стабильный. ([example.com](https://example.com/rates?ref=1))",
			want:  "Курс сегодня стабильный.",
		},
		{
			name:  "link_only_never_emits_legacy_notice",
			input: "[example.com](https://example.com/only)",
			want:  "",
		},
		{
			name:  "bare_url_only_never_emits_legacy_notice",
			input: "https://example.com/only",
			want:  "",
		},
		{
			name:  "explicit_legacy_notice_stripped_from_answer",
			input: "Ответ готов. " + legacyNotice,
			want:  "Ответ готов.",
		},
		{
			name:  "standalone_legacy_notice_stripped",
			input: legacyNotice,
			want:  "",
		},
		{
			name:  "combined_markdown_link_and_legacy_notice",
			input: "Матч в восемь вечера. ([sports.example.org](https://sports.example.org/match)) " + legacyNotice,
			want:  "Матч в восемь вечера.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := speechText(tc.input)
			if got != tc.want {
				t.Fatalf("speechText(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if strings.Contains(strings.ToLower(got), "ссылка доступна в текстовом ответе") {
				t.Fatalf("speechText(%q) leaked legacy notice: %q", tc.input, got)
			}
			if strings.Contains(got, "https://") || strings.Contains(got, "http://") {
				t.Fatalf("speechText(%q) leaked raw URL: %q", tc.input, got)
			}
		})
	}

	// End-to-end check: verify Native sends cleaned text to TtsGenerate.
	const answer = "Билеты уже в продаже. ([tickets.example.org](https://tickets.example.org/buy)) " + legacyNotice
	engine := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		return answer, nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "llm"
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	n, up, down := soundSession(t, engine)
	if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("ux-link-strip")); err != nil {
		t.Fatal(err)
	}
	for {
		frame := nextSoundFrame(t, up)
		ev := frame.Client.GetEvent()
		if ev.GetTtsGenerate() == nil {
			continue
		}
		gotTTS := ev.GetTtsGenerate().GetText()
		if gotTTS != "Билеты уже в продаже." {
			t.Fatalf("TtsGenerate text = %q, want %q", gotTTS, "Билеты уже в продаже.")
		}
		feedSpeech(t, n, ev.GetHeader().GetMessageId(), 88, true)
		break
	}
	for {
		frame := nextSoundFrame(t, down)
		if resp := frame.Server.GetEvent().GetAliceResponse(); resp != nil && !resp.GetResponse().GetIsStreaming() {
			if gotVoice := resp.GetVoiceResponse().GetOutputSpeech().GetText(); gotVoice != "Билеты уже в продаже." {
				t.Fatalf("OutputSpeech = %q, want %q", gotVoice, "Билеты уже в продаже.")
			}
		}
		if frame.Server.GetStreamControl().GetClose() != nil {
			break
		}
	}
}

// Voice UX Contract (c): fastpath acknowledgments ("Спасибо" etc.) never emit
// "Пожалуйста!" and never repeat the same phrase back-to-back.
func TestVoiceUXContractFastpathThanksNeverPozhaluystaOrRepeat(t *testing.T) {
	// Ensure the static pool itself never contains "Пожалуйста".
	for _, phrase := range fastRepliesThanks {
		if strings.Contains(strings.ToLower(phrase), "пожалуйста") {
			t.Fatalf("fastRepliesThanks contains forbidden phrase: %q", phrase)
		}
	}

	inputs := []string{"Спасибо", "Алиса, спасибо!", "Большое спасибо", "Благодарю"}
	seen := make(map[string]bool)
	prev := ""
	now := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 50; i++ {
		q := inputs[i%len(inputs)]
		got, ok := tryFastPathAt(q, "UTC", now, nil)
		if !ok {
			t.Fatalf("iter %d (%q): expected fastpath match", i, q)
		}
		if strings.TrimSpace(got) == "" {
			t.Fatalf("iter %d (%q): empty fastpath reply", i, q)
		}
		if strings.Contains(strings.ToLower(got), "пожалуйста") {
			t.Fatalf("iter %d (%q): emitted forbidden 'Пожалуйста': %q", i, q, got)
		}
		if got == prev {
			t.Fatalf("iter %d (%q): repeated back-to-back reply: %q", i, q, got)
		}
		seen[got] = true
		prev = got
	}
	if len(seen) < 4 {
		t.Fatalf("expected varied acknowledgments, saw only %d distinct replies: %v", len(seen), seen)
	}
}
