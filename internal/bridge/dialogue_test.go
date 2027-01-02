package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestHomeQuestionRoutesOneFreeFormReply(t *testing.T) {
	const question = "Выключить весь свет во всём доме или только в спальне?"
	var replies []string
	e := &Engine{
		Home: homeFunc(func(_ context.Context, text string) (string, error) {
			replies = append(replies, text)
			if len(replies) == 1 {
				return question, nil
			}
			return "Готово.", nil
		}),
		LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
			return `{"route":"yandex"}`, nil
		}),
	}
	ctx := dialogue.WithSpeaker(t.Context(), "street")
	if got, err := e.Resolve(ctx, "Выключи свет"); err != nil || got.Answer != question {
		t.Fatal(got, err)
	}
	const reply = "Во всей квартире"
	other := dialogue.WithSpeaker(t.Context(), "another-speaker")
	if got := e.Decide(other, reply); got.Route != "yandex" {
		t.Fatal("another speaker inherited the question", got)
	}
	// Voice requests reserve their ticket before the recognizer supplies text.
	prepared := e.Prepare(ctx)
	decision := e.Decide(prepared, reply)
	if decision.Route != "home" || decision.Source != "dialogue" {
		t.Fatal("free-form reply went to the classifier", decision)
	}
	if _, err := e.ResolveDecision(prepared, reply, decision); err != nil || len(replies) != 2 || replies[1] != reply {
		t.Fatal(replies, err)
	}
	if got := e.Decide(ctx, reply); got.Route != "yandex" {
		t.Fatal("completed home action captured a new request", got)
	}
}

func TestExplicitRouteOverridesHomeFollowup(t *testing.T) {
	for _, text := range []string{"Какая погода сегодня", "спроси нейросеть: новый вопрос", "начни новый разговор"} {
		t.Run(text, func(t *testing.T) {
			e := &Engine{Home: homeFunc(func(context.Context, string) (string, error) {
				return "Включить только доступные?", nil
			}), LLM: completionFunc(func(_ context.Context, messages []llm.Message, structured bool) (string, error) {
				if structured {
					return `{"route":"yandex"}`, nil
				}
				if len(messages) != 2 {
					t.Errorf("new LLM topic inherited home conversation: %+v", messages)
				}
				return "Новый ответ", nil
			})}
			if _, err := e.Resolve(t.Context(), "Включи свет в кабинете"); err != nil {
				t.Fatal(err)
			}
			if result, err := e.Resolve(t.Context(), text); err != nil || result.Route == "home" {
				t.Fatalf("explicit route retained home: %+v %v", result, err)
			}
			if got := e.Decide(t.Context(), "да"); got.Route == "home" {
				t.Fatal("obsolete home confirmation remained active", got)
			}
		})
	}
}

func TestSupersededHomeAnswerDoesNotReplaceNewTopic(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	e := &Engine{Home: homeFunc(func(context.Context, string) (string, error) {
		close(entered)
		<-release
		return "Включить только доступные?", nil
	}), LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) { return "Новый ответ", nil })}
	ctx := dialogue.WithSpeaker(t.Context(), "same-speaker")
	done := make(chan error, 1)
	go func() { _, err := e.Resolve(ctx, "Включи свет в кабинете"); done <- err }()
	<-entered
	if _, err := e.Resolve(ctx, "спроси нейросеть: новый вопрос"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("superseded home reply was accepted: %v", err)
	}
	if snapshot := e.dialogue().View(ctx); snapshot.Route != "llm" || len(snapshot.Messages) != 2 || snapshot.Messages[1].Content != "Новый ответ" {
		t.Fatalf("old home reply replaced newer context: %+v", snapshot)
	}
}

func TestFollowupKeepsPreviousQuestionAndAnswer(t *testing.T) {
	calls := 0
	e := &Engine{LLM: completionFunc(func(ctx context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		calls++
		if calls == 2 {
			if len(m) != 4 || m[1].Content != "о чём мы сегодня общались?" || m[2].Role != "assistant" || m[2].Content != "Сегодня говорили о музыке." || m[3].Content != "а вчера?" {
				t.Errorf("followup lost dialogue: %+v", m)
			}
		}
		return "Сегодня говорили о музыке.", nil
	})}
	first, err := e.Resolve(t.Context(), "о чём мы сегодня общались?")
	if err != nil || first.Route != "llm" {
		t.Fatal(first, err)
	}
	next, err := e.Resolve(t.Context(), "а вчера?")
	if err != nil || next.Route != "llm" || calls != 2 {
		t.Fatalf("followup not local: %+v err=%v calls=%d", next, err, calls)
	}
}

func TestExplicitNewRouteEndsLocalDialogue(t *testing.T) {
	e := &Engine{LLM: completionFunc(func(_ context.Context, _ []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		return "Первый ответ", nil
	})}
	e.Resolve(t.Context(), "спроси нейросеть: первый вопрос")
	if got, err := e.Resolve(t.Context(), "какая погода сегодня"); err != nil || got.Route != "yandex" {
		t.Fatal(got, err)
	}
	if got := e.Decide(t.Context(), "а вчера?"); got.Route != "yandex" {
		t.Fatal("stale local topic captured cloud followup", got)
	}
}

func TestResetDialogueHasNoModelCall(t *testing.T) {
	e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		for _, v := range m {
			if strings.Contains(v.Content, "начни новый разговор") {
				t.Fatal("reset reached model")
			}
		}
		return "Первый ответ", nil
	})}
	e.Resolve(t.Context(), "спроси нейросеть: первый вопрос")
	result, err := e.Resolve(t.Context(), "начни новый разговор")
	if err != nil || result.Route != "llm" || result.Answer != "Начинаем новый разговор." {
		t.Fatalf("reset failed: %+v %v", result, err)
	}
	if e.Decide(t.Context(), "а вчера?").Route != "yandex" {
		t.Fatal("reset retained dialogue")
	}
}

func TestClassifierReceivesRecentDialogue(t *testing.T) {
	classified := false
	e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			classified = true
			if len(m) != 4 || m[1].Content != "спроси нейросеть: расскажи о звёздах" || m[2].Content != "Ответ о звёздах" {
				t.Errorf("classifier lost context: %+v", m)
			}
			return `{"route":"llm"}`, nil
		}
		return "Ответ о звёздах", nil
	})}
	e.Resolve(t.Context(), "спроси нейросеть: расскажи о звёздах")
	e.Resolve(t.Context(), "Можно объяснить это иначе")
	if !classified {
		t.Fatal("classifier not exercised")
	}
}

func TestFailedAnswerIsNotRemembered(t *testing.T) {
	e := &Engine{LLM: completionFunc(func(_ context.Context, _ []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		return "", context.DeadlineExceeded
	})}
	if _, err := e.Resolve(t.Context(), "спроси нейросеть: первый вопрос"); err == nil {
		t.Fatal("failure hidden")
	}
	if e.Decide(t.Context(), "а вчера?").Route != "yandex" {
		t.Fatal("failed answer created a topic")
	}
}

func TestSlowClassifierCannotUndoNewerDialogueTurn(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "new-answer", true: "reset"}[reset], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			e := &Engine{LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
				if structured {
					close(entered)
					<-release
					if reset {
						return `{"route":"llm"}`, nil
					}
					return `{"route":"yandex"}`, nil
				}
				return "Новый ответ", nil
			})}
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.Resolve(t.Context(), "Старый неоднозначный вопрос")
			}()
			<-entered
			if reset {
				e.Resolve(t.Context(), "начни новый разговор")
			} else {
				e.Resolve(t.Context(), "спроси нейросеть: новый вопрос")
			}
			close(release)
			<-done
			got := e.dialogue().View(t.Context())
			if reset {
				if len(got.Messages) != 0 {
					t.Fatal("old classifier resurrected reset context")
				}
			} else {
				if len(got.Messages) != 2 || got.Messages[0].Content != "спроси нейросеть: новый вопрос" {
					t.Fatal("old classifier erased newer context")
				}
			}
		})
	}
}

func TestSideCommandsAndFastpathPreserveDialogue(t *testing.T) {
	newTurboEngine := func(t *testing.T, rules []RoutingRule, llmFn completionFunc, cache *AnswerCache) *Engine {
		t.Helper()
		e := &Engine{
			LLM:         llmFn,
			AnswerCache: cache,
		}
		cfg := DefaultRoutingConfig()
		cfg.Rules = rules
		cfg.DefaultRoute = "llm"
		disabled := false
		cfg.Classifier.Enabled = &disabled
		if err := e.SetRouting(cfg); err != nil {
			t.Fatal(err)
		}
		return e
	}

	containsTurn := func(msgs []llm.Message, role, want string) bool {
		for _, m := range msgs {
			if m.Role == role && m.Content == want {
				return true
			}
		}
		return false
	}

	t.Run("fastpath preserves prior llm history", func(t *testing.T) {
		var calls int
		var secondMsgs []llm.Message
		e := newTurboEngine(t, nil, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			calls++
			if calls == 1 {
				return "Марс — четвёртая планета от Солнца.", nil
			}
			secondMsgs = append([]llm.Message(nil), m...)
			return "У Марса два спутника.", nil
		}, nil)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-fastpath")

		if res, err := e.Resolve(ctx, "Расскажи про Марс"); err != nil || res.Route != "llm" {
			t.Fatalf("first turn failed: res=%+v err=%v", res, err)
		}
		if d := e.Decide(ctx, "Спасибо"); d.Route != "fastpath" {
			t.Fatalf("expected fastpath for Спасибо, got %+v", d)
		}
		thanksRes, err := e.Resolve(ctx, "Спасибо")
		if err != nil || thanksRes.Route != "llm" || !thanksRes.fastPath || strings.TrimSpace(thanksRes.Answer) == "" {
			t.Fatalf("fastpath turn failed: res=%+v err=%v", thanksRes, err)
		}
		if calls != 1 {
			t.Fatalf("fastpath unexpectedly invoked LLM: calls=%d", calls)
		}
		if res, err := e.Resolve(ctx, "А сколько там спутников?"); err != nil || res.Route != "llm" {
			t.Fatalf("followup turn failed: res=%+v err=%v", res, err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", calls)
		}
		if !containsTurn(secondMsgs, "user", "Расскажи про Марс") || !containsTurn(secondMsgs, "assistant", "Марс — четвёртая планета от Солнца.") {
			t.Fatalf("fastpath cleared prior LLM dialogue: %+v", secondMsgs)
		}
	})

	t.Run("speaker_playback preserves prior llm history", func(t *testing.T) {
		var calls int
		var secondMsgs []llm.Message
		rules := []RoutingRule{
			{Name: "speaker_playback", Route: "yandex", Match: RoutingMatch{Regex: TurboSpeakerPlaybackPattern}},
		}
		e := newTurboEngine(t, rules, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			calls++
			if calls == 1 {
				return "Марс — четвёртая планета от Солнца.", nil
			}
			secondMsgs = append([]llm.Message(nil), m...)
			return "У Марса два спутника.", nil
		}, nil)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-playback")

		if res, err := e.Resolve(ctx, "Расскажи про Марс"); err != nil || res.Route != "llm" {
			t.Fatalf("first turn failed: res=%+v err=%v", res, err)
		}
		for _, cmd := range []string{"Громче", "Следующую"} {
			d := e.Decide(ctx, cmd)
			if d.Route != "yandex" || d.Rule != "speaker_playback" {
				t.Fatalf("expected speaker_playback for %q, got %+v", cmd, d)
			}
			if res, err := e.ResolveDecision(ctx, cmd, d); err != nil || res.Route != "yandex" {
				t.Fatalf("speaker_playback %q failed: res=%+v err=%v", cmd, res, err)
			}
		}
		if calls != 1 {
			t.Fatalf("speaker_playback invoked LLM: calls=%d", calls)
		}
		if res, err := e.Resolve(ctx, "А сколько там спутников?"); err != nil || res.Route != "llm" {
			t.Fatalf("followup turn failed: res=%+v err=%v", res, err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", calls)
		}
		if !containsTurn(secondMsgs, "user", "Расскажи про Марс") || !containsTurn(secondMsgs, "assistant", "Марс — четвёртая планета от Солнца.") {
			t.Fatalf("speaker_playback cleared prior LLM dialogue: %+v", secondMsgs)
		}
	})

	t.Run("yandex_actions preserves prior llm history", func(t *testing.T) {
		var calls int
		var secondMsgs []llm.Message
		rules := []RoutingRule{
			{Name: "yandex_actions", Route: "yandex", Match: RoutingMatch{Regex: TurboYandexActionsPattern}},
		}
		e := newTurboEngine(t, rules, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			calls++
			if calls == 1 {
				return "Марс — четвёртая планета от Солнца.", nil
			}
			secondMsgs = append([]llm.Message(nil), m...)
			return "У Марса два спутника.", nil
		}, nil)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-actions")

		if res, err := e.Resolve(ctx, "Расскажи про Марс"); err != nil || res.Route != "llm" {
			t.Fatalf("first turn failed: res=%+v err=%v", res, err)
		}
		d := e.Decide(ctx, "Поставь таймер на 5 минут")
		if d.Route != "yandex" || d.Rule != "yandex_actions" {
			t.Fatalf("expected yandex_actions, got %+v", d)
		}
		if res, err := e.ResolveDecision(ctx, "Поставь таймер на 5 минут", d); err != nil || res.Route != "yandex" {
			t.Fatalf("yandex_actions failed: res=%+v err=%v", res, err)
		}
		if calls != 1 {
			t.Fatalf("yandex_actions invoked LLM: calls=%d", calls)
		}
		if res, err := e.Resolve(ctx, "А сколько там спутников?"); err != nil || res.Route != "llm" {
			t.Fatalf("followup turn failed: res=%+v err=%v", res, err)
		}
		if calls != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", calls)
		}
		if !containsTurn(secondMsgs, "user", "Расскажи про Марс") || !containsTurn(secondMsgs, "assistant", "Марс — четвёртая планета от Солнца.") {
			t.Fatalf("yandex_actions cleared prior LLM dialogue: %+v", secondMsgs)
		}
	})

	t.Run("fastpath math commits and continuation bypasses answer cache", func(t *testing.T) {
		var calls int
		var followupMsgs []llm.Message
		cache := NewAnswerCache(16)
		cache.Put("Прибавь ещё 8", "Устаревший ответ из кэша.")
		cache.Put("Короче", "Кэш короче.")

		e := newTurboEngine(t, nil, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			calls++
			followupMsgs = append([]llm.Message(nil), m...)
			return "50.", nil
		}, cache)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-math")

		first, err := e.Resolve(ctx, "Сколько будет 15 плюс 27")
		if err != nil || first.Route != "llm" || !first.fastPath || first.Answer != "Сорок два." {
			t.Fatalf("fastpath math failed: res=%+v err=%v", first, err)
		}
		if calls != 0 {
			t.Fatalf("fastpath math should not call LLM, got %d", calls)
		}

		for _, phrase := range []string{
			"Прибавь ещё 8", "Прибавь 8", "Вычти 5", "Умножь на 2", "Раздели на 3",
			"Короче", "Проще", "Повтори", "А если иначе",
			"Скажи по-другому", "Другой вариант", "Перефразируй", "Уточни",
		} {
			if !hasRussianAnaphora(phrase) {
				t.Fatalf("expected hasRussianAnaphora(%q) == true", phrase)
			}
		}

		next, err := e.Resolve(ctx, "Прибавь ещё 8")
		if err != nil || next.Route != "llm" || next.Answer != "50." {
			t.Fatalf("math continuation failed: res=%+v err=%v", next, err)
		}
		if calls != 1 {
			t.Fatalf("math continuation hit AnswerCache instead of LLM: calls=%d", calls)
		}
		if !containsTurn(followupMsgs, "user", "Сколько будет 15 плюс 27") || !containsTurn(followupMsgs, "assistant", "Сорок два.") {
			t.Fatalf("math continuation missing fastpath turn in messages: %+v", followupMsgs)
		}

		shorter, err := e.Resolve(ctx, "Короче")
		if err != nil || shorter.Route != "llm" || calls != 2 {
			t.Fatalf("short continuation hit AnswerCache: res=%+v err=%v calls=%d", shorter, err, calls)
		}
	})

	t.Run("speculative fastpath does not commit before confirmation", func(t *testing.T) {
		e := newTurboEngine(t, nil, func(_ context.Context, _ []llm.Message, _ bool) (string, error) {
			return "unused", nil
		}, nil)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-spec-fp")
		specCtx := withSpeculativeRun(ctx)
		res, err := e.Resolve(specCtx, "Сколько будет 15 плюс 27")
		if err != nil || !res.fastPath || res.Answer != "Сорок два." {
			t.Fatalf("speculative fastpath failed: res=%+v err=%v", res, err)
		}
		if snap := e.dialogue().View(ctx); len(snap.Messages) != 0 {
			t.Fatalf("speculative fastpath polluted dialogue store: %+v", snap)
		}
	})

	t.Run("single-word and history-conditioned turns never poison answer cache", func(t *testing.T) {
		var calls int
		cache := NewAnswerCache(16)
		e := newTurboEngine(t, nil, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			calls++
			return "Ответ #" + string(rune('0'+calls)), nil
		}, cache)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-otvechay")

		if _, err := e.Resolve(ctx, "Расскажи про Иоанна Кронштадтского"); err != nil {
			t.Fatal(err)
		}
		first, err := e.Resolve(ctx, "Отвечай")
		if err != nil || first.Answer != "Ответ #2" {
			t.Fatalf("first Отвечай failed: res=%+v err=%v", first, err)
		}
		if _, err := e.Resolve(ctx, "Сегодня день памяти Иоанна Кронштадтского"); err != nil {
			t.Fatal(err)
		}
		second, err := e.Resolve(ctx, "Отвечай")
		if err != nil || second.Answer != "Ответ #4" || calls != 4 {
			t.Fatalf("second Отвечай hit stale AnswerCache: res=%+v err=%v calls=%d", second, err, calls)
		}
		// Multi-word answer generated with history must also not populate AnswerCache.
		if _, ok := cache.Get("Сегодня день памяти Иоанна Кронштадтского"); ok {
			t.Fatal("history-conditioned LLM answer unexpectedly polluted AnswerCache")
		}
	})

	t.Run("yandex cloud turn carries context into immediate llm followup", func(t *testing.T) {
		var gotMsgs []llm.Message
		rules := []RoutingRule{
			{Name: "yandex_services", Route: "yandex", Match: RoutingMatch{ContainsAny: []string{"погода", "погоду"}}},
		}
		e := newTurboEngine(t, rules, func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			gotMsgs = append([]llm.Message(nil), m...)
			return "Слякоть и плюс два — так себе погода.", nil
		}, nil)
		ctx := dialogue.WithSpeaker(t.Context(), "sp-weather")

		wCtx := e.Prepare(ctx)
		if res, err := e.Resolve(wCtx, "Сегодня хорошая погода будет"); err != nil || res.Route != "yandex" {
			t.Fatalf("weather route failed: res=%+v err=%v", res, err)
		}
		e.RecordCloudTurn(wCtx, "Сегодня хорошая погода будет", cleanCloudDialogueText("Сейчас <[pause none]> +2. Снег с дождём."))

		// Elliptical followup after Yandex weather stays on Yandex.
		if d := e.Decide(ctx, "А завтра?"); d.Route != "yandex" {
			t.Fatalf("elliptical weather followup left yandex: %+v", d)
		}

		// Explicit LLM question right after Yandex weather sees the weather answer.
		res, err := e.Resolve(ctx, "Как ты её лично оцениваешь")
		if err != nil || res.Route != "llm" {
			t.Fatalf("llm weather followup failed: res=%+v err=%v", res, err)
		}
		if !containsTurn(gotMsgs, "user", "Сегодня хорошая погода будет") ||
			!containsTurn(gotMsgs, "assistant", "Сейчас +2. Снег с дождём.") {
			t.Fatalf("LLM did not receive prior Yandex weather turn: %+v", gotMsgs)
		}
	})
}
