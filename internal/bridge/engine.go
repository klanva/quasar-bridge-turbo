package bridge

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/configvoice"
	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/playback"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/webaddress"
)

const defaultSystemPrompt = "Ты голосовой помощник пользователя. Отвечай по-русски, кратко и по существу, обычно до трёх предложений. Ответ будет прочитан вслух: без Markdown и служебных рассуждений. Если нужен веб-поиск, делай не более одного короткого поискового запроса и сразу отвечай по результатам без повторных поисков. Выполняй внешние действия только доступными инструментами по явному запросу пользователя. Не заявляй о выполнении действий без успешного результата инструмента; если инструмента нет, прямо скажи об этом. Для Home Assistant есть отдельный обработчик умного дома."

type Completer interface {
	Complete(context.Context, []llm.Message, bool) (string, error)
}
type HomeHandler interface {
	Handle(context.Context, string) (string, error)
}
type PlaybackController interface {
	Active(context.Context) bool
	Control(context.Context, string) (string, error)
}
type MusicStarter interface {
	CanStartMusic(string) bool
	StartMusic(context.Context, string) (string, error)
}
type Engine struct {
	Configuration bool
	Recovery      func(context.Context, string) (string, error)
	SystemPrompt  string
	Diagnostics   func(context.Context, bool) (string, error)
	AirPlay       AirPlayController
	LLM           Completer
	Assistant     Completer
	Home          HomeHandler
	Playback      PlaybackController
	Music         MusicStarter
	Dialogue            *dialogue.Store
	TTSMarkup           bool
	PerRequestTTSMarkup bool
	SmartWebSearch      bool
	Tuning              *RuntimeTuning
	AnswerCache         *AnswerCache
	FastPathStatus      func() (string, time.Duration)
	Timezone            string
	// StripPrefixes are model addresses removed only from outbound requests.
	// An empty list disables stripping.
	StripPrefixes []string
	dialogueOnce  sync.Once
	routing       atomic.Pointer[RoutingPolicy]
}

type speculativeRunKey struct{}

func withSpeculativeRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, speculativeRunKey{}, true)
}

func isSpeculativeRun(ctx context.Context) bool {
	v, _ := ctx.Value(speculativeRunKey{}).(bool)
	return v
}

// AllowsSpeculative reports whether speculative ASR -> LLM pre-launch is safe.
func (e *Engine) AllowsSpeculative() bool {
	return e.Assistant == nil
}

// PreviewFastPath computes a read-only local fastpath answer without mutating
// dialogue state or tickets (used for speculative Pre-TTS before EndOfUtt).
func (e *Engine) PreviewFastPath(text string) (string, bool) {
	if ShouldUsePerRequestTTSMarkup(text) {
		return "", false
	}
	return TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus)
}

// CommitSpeculative persists a confirmed speculative hit into dialogue history.
func (e *Engine) CommitSpeculative(ctx context.Context, text string, res Resolution) {
	if res.Route != "llm" || strings.TrimSpace(res.Answer) == "" {
		return
	}
	ctx, _, ticket := e.dialogue().Start(ctx)
	if !e.dialogue().Current(ctx, ticket) {
		return
	}
	_ = e.dialogue().Commit(ctx, ticket, text, res.Answer, res.private)
}

// PreviewRoute performs a pure read-only route decision without touching
// dialogue state or invoking the classifier LLM.
func (e *Engine) PreviewRoute(ctx context.Context, text string) RouteDecision {
	p := e.policy()
	if configvoice.RecoveryAction(text) != "" {
		return RouteDecision{Route: "recovery", Source: "bridge_recovery"}
	}
	if _, ok := configvoice.DiagnosticsCommand(text); ok {
		return RouteDecision{Route: "diagnostics", Source: "bridge_diagnostics"}
	}
	if e.AirPlay != nil && airPlayCommand(text) != "" {
		return RouteDecision{Route: "airplay", Source: "airplay"}
	}
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if e.Playback != nil && playback.Command(text) != "" && e.Playback.Active(ctx) {
		return RouteDecision{Route: "playback", Source: "playback"}
	}
	wakewordTag, _ := ctx.Value(wakewordTagKey{}).(string)
	if d, ok := p.match(text, wakewordTag); ok {
		if d.Route == "home" && e.Home == nil {
			d.Route = "yandex"
			d.Source = "home_disabled"
		}
		if d.Route == "llm" && e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		if d.Route == "llm" {
			needMarkup := ShouldUsePerRequestTTSMarkup(text)
			d.ttsMarkupKnown = true
			d.ttsMarkupNeeded = needMarkup
			if !needMarkup {
				if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
					return RouteDecision{Route: "fastpath", Source: "fastpath", fastPathAnswer: ans, hasFastPath: true, ttsMarkupKnown: true}
				}
			}
		}
		return d
	}
	if snap := e.dialogue().View(ctx); len(snap.Messages) > 0 && dialogue.IsFollowup(text) && snap.Route != "" {
		route := snap.Route
		if route == "home" && e.Home == nil {
			return RouteDecision{Route: "yandex", Source: "home_disabled"}
		}
		return RouteDecision{Route: route, Source: "dialogue"}
	}
	if !p.classifierEnabled {
		route := p.defaultRoute
		if route == "home" && e.Home == nil {
			return RouteDecision{Route: "yandex", Source: "home_disabled"}
		}
		if route == "llm" {
			needMarkup := ShouldUsePerRequestTTSMarkup(text)
			if !needMarkup {
				if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
					return RouteDecision{Route: "fastpath", Source: "fastpath", fastPathAnswer: ans, hasFastPath: true, ttsMarkupKnown: true}
				}
			}
			return RouteDecision{Route: route, Source: "default", ttsMarkupKnown: true, ttsMarkupNeeded: needMarkup}
		}
		return RouteDecision{Route: route, Source: "default"}
	}
	return RouteDecision{Route: "classify", Source: "default"}
}

func (e *Engine) dialogue() *dialogue.Store {
	e.dialogueOnce.Do(func() {
		if e.Dialogue == nil {
			e.Dialogue = dialogue.New(dialogue.DefaultConfig())
		}
	})
	return e.Dialogue
}

// Prepare reserves this speaker's request before ASR/classification can finish late.
func (e *Engine) Prepare(ctx context.Context) context.Context {
	if ctx.Err() != nil {
		return ctx
	}
	ctx, _, _ = e.dialogue().Start(ctx)
	return ctx
}

func (e *Engine) Resolve(ctx context.Context, text string) (Resolution, error) {
	return e.ResolveDecision(ctx, text, e.Decide(ctx, text))
}
func (e *Engine) ResolveDecision(ctx context.Context, text string, decision RouteDecision) (Resolution, error) {
	route := decision.Route
	if decision.prepared {
		ctx = e.dialogue().Use(ctx, decision.ticket)
	} else {
		ctx = e.Prepare(ctx)
	}
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	if ctx.Err() != nil {
		return Resolution{Route: route}, ctx.Err()
	}

	if !e.dialogue().Current(ctx, ticket) {
		return Resolution{Route: route}, context.Canceled
	}
	if decision.Source == "dialogue_retry" {
		return e.retryQuestion(ctx, ticket)
	}
	if decision.Source == "dialogue_reset" {
		e.dialogue().ClearReplay(ctx, ticket)
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		return Resolution{Route: "llm", Answer: "Начинаем новый разговор."}, nil
	}
	if ((route != "llm" && route != "home") || (snapshot.Route != "" && snapshot.Route != route)) && !preservesDialogue(decision, snapshot) {
		if !e.dialogue().Clear(ctx, ticket) {
			return Resolution{Route: route}, context.Canceled
		}
		snapshot = dialogue.Snapshot{}
	}
	result := Resolution{Route: route}
	switch route {
	case "command":
		if decision.handler == nil {
			err := errors.New("routing command is unavailable")
			origin, _ := ctx.Value(commandOriginKey{}).(commandOrigin)
			slog.Error("routing_command_failed", "command", decision.Command, "source", decision.Source, "rule", decision.Rule, "request", origin.logTag, "stage", "resolve", "error", err)
			return result, err
		}
		answer, err := decision.handler.run(ctx, text, decision)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "diagnostics":
		enabled, ok := configvoice.DiagnosticsCommand(text)
		if !ok || e.Diagnostics == nil {
			return result, errors.New("live diagnostics control is unavailable")
		}
		answer, err := e.Diagnostics(ctx, enabled)
		result.Answer = answer
		return result, err
	case "recovery":
		action := configvoice.RecoveryAction(text)
		if action == "" || e.Recovery == nil {
			return result, errors.New("emergency recovery is unavailable")
		}
		answer, err := e.Recovery(ctx, action)
		if err == nil {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "airplay":
		if e.AirPlay == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := airPlayCommand(text)
		if decision.Source == "airplay_media" {
			controller, ok := e.AirPlay.(AirPlayMediaController)
			if !ok || !controller.Active(ctx) {
				return Resolution{Route: "yandex"}, nil
			}
			action = airPlayMediaCommand(text)
			if action == "" {
				return result, errors.New("unknown AirPlay media control")
			}
			answer, err := controller.ControlMedia(ctx, action)
			result.Answer = answer
			return result, err
		}
		if action == "" {
			return result, errors.New("unknown AirPlay control")
		}
		answer, err := e.AirPlay.Control(ctx, action)
		if err == nil && action == "start" {
			reply.SuppressListening(ctx)
		}
		result.Answer = answer
		return result, err
	case "music":
		if e.Music == nil {
			return result, errors.New("music playback is unavailable")
		}
		answer, err := e.Music.StartMusic(ctx, text)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "playback":
		if e.Playback == nil {
			return Resolution{Route: "yandex"}, nil
		}
		action := playback.Command(text)
		if action == "" {
			return result, errors.New("unknown playback control")
		}
		answer, err := e.Playback.Control(ctx, action)
		if !e.dialogue().Current(ctx, ticket) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "home":
		if e.Home == nil {
			return Resolution{Route: "yandex"}, nil
		}
		question := e.stripModelPrefix(text)
		var answer string
		var err error
		if contextual, ok := e.Home.(interface {
			HandleDialogue(context.Context, string, []llm.Message) (string, error)
		}); ok {
			answer, err = contextual.HandleDialogue(ctx, question, snapshot.Messages)
		} else {
			answer, err = e.Home.Handle(ctx, question)
		}
		if !e.dialogue().Current(ctx, ticket) || (err == nil && !e.dialogue().CommitRoute(ctx, ticket, "home", question, answer, false)) {
			return result, context.Canceled
		}
		result.Answer = answer
		return result, err
	case "fastpath":
		if decision.hasFastPath {
			return e.finishFastPath(ctx, ticket, snapshot, text, decision.fastPathAnswer)
		}
		if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
			return e.finishFastPath(ctx, ticket, snapshot, text, ans)
		}
		return e.fallbackWithState(ctx, text, snapshot, ticket, decision.ttsMarkupKnown, decision.ttsMarkupNeeded)
	case "llm":
		needMarkup := decision.ttsMarkupNeeded
		if !decision.ttsMarkupKnown {
			needMarkup = ShouldUsePerRequestTTSMarkup(text)
		}
		// If PreviewRoute/Decide already ran TryFastPath and returned "llm" (not "fastpath"),
		// skip running TryFastPath a second time.
		if !needMarkup && !decision.ttsMarkupKnown {
			if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
				return e.finishFastPath(ctx, ticket, snapshot, text, ans)
			}
		}
		return e.fallbackWithState(ctx, text, snapshot, ticket, true, needMarkup)
	default:
		return Resolution{Route: "yandex"}, nil
	}
}

func preservesDialogue(decision RouteDecision, snapshot dialogue.Snapshot) bool {
	if decision.Route == "fastpath" && (snapshot.Route == "" || snapshot.Route == "llm") {
		return true
	}
	if snapshot.Route == "llm" && (decision.Route == "playback" || decision.Route == "airplay" || decision.Rule == "speaker_playback" || decision.Rule == "yandex_actions") {
		return true
	}
	return false
}

func (e *Engine) finishFastPath(ctx context.Context, ticket dialogue.Ticket, snapshot dialogue.Snapshot, text, ans string) (Resolution, error) {
	res := Resolution{Route: "llm", Answer: ans, fastPath: true}
	if !isSpeculativeRun(ctx) && (snapshot.Route == "" || snapshot.Route == "llm") {
		if !e.dialogue().Commit(ctx, ticket, text, ans, false) {
			return Resolution{Route: "llm"}, context.Canceled
		}
	}
	return res, nil
}
func (e *Engine) Fallback(ctx context.Context, text string) (Resolution, error) {
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	return e.fallbackWithState(ctx, text, snapshot, ticket, false, false)
}

func (e *Engine) fallbackWithState(ctx context.Context, text string, snapshot dialogue.Snapshot, ticket dialogue.Ticket, markupKnown, markupNeeded bool) (Resolution, error) {
	if strings.Contains(strings.ToLower(text), "сайт") || webaddress.MusicRequest(text) {
		text = webaddress.Normalize(text)
	}
	r := Resolution{Route: "llm"}
	if e.LLM == nil && e.Assistant == nil {
		return r, errors.New("LLM is not configured")
	}
	answerer := e.LLM
	if e.Assistant != nil {
		answerer = e.Assistant
	}
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	system := e.SystemPrompt
	if strings.TrimSpace(system) == "" {
		system = defaultSystemPrompt
	}
	useMarkup := e.TTSMarkup
	if !useMarkup && (e.PerRequestTTSMarkup || e.Tuning != nil) {
		if markupKnown {
			useMarkup = markupNeeded
		} else {
			useMarkup = ShouldUsePerRequestTTSMarkup(text)
		}
	}
	if useMarkup {
		system += ttsMarkupPrompt
	}
	if strings.TrimSpace(e.Timezone) != "" {
		system += "\n" + formatPromptDateLine(e.Timezone, time.Now())
	}
	messages := make([]llm.Message, 0, 2+len(snapshot.Messages))
	messages = append(messages, llm.Message{Role: "system", Content: system})
	// Trust dialogue_context TTL (already bounded to 120s / 3 turns / 2000 chars)
	// so multi-turn follow-ups after a 20-30s voice reply never hit surprise amnesia.
	attachHistory := len(snapshot.Messages) > 0
	momentNote := ""
	if attachHistory {
		momentNote = formatTurnMomentNote(turnMomentFrom(ctx), snapshot.LastTurnAt, time.Now())
	} else if m := turnMomentFrom(ctx); m.MusicPlaying {
		momentNote = formatTurnMomentNote(m, time.Time{}, time.Now())
	}
	isFollowupOrAnaphora := attachHistory && (dialogue.IsFollowup(text) || hasRussianAnaphora(text))
	standalone := !isFollowupOrAnaphora && momentNote == ""
	cacheEligible := e.AnswerCache != nil && e.Assistant == nil && !useMarkup && standalone
	if cacheEligible {
		if cached, ok := e.AnswerCache.Get(text); ok {
			r.setModelAnswer(cached, false)
			if isSpeculativeRun(ctx) {
				return r, nil
			}
			if !e.dialogue().Commit(ctx, ticket, text, r.Answer, false) {
				return Resolution{Route: r.Route}, context.Canceled
			}
			return r, nil
		}
	}
	if attachHistory {
		messages = append(messages, snapshot.Messages...)
	}
	userContent := text
	if momentNote != "" {
		userContent = momentNote + text
	}
	messages = append(messages, llm.Message{Role: "user", Content: userContent})
	messages = e.modelMessages(messages)
	private := snapshot.PrivateHistory
	llmCtx := ctx
	smartWS := e.SmartWebSearch
	if e.Tuning != nil {
		smartWS = e.Tuning.SmartWebSearch.Load()
	}
	webKnown := false
	webNeeded := false
	if smartWS {
		webKnown = true
		webNeeded = needsWebSearch(text)
		if !webNeeded && isFollowupOrAnaphora {
			for i := len(snapshot.Messages) - 1; i >= 0; i-- {
				if snapshot.Messages[i].Role == "user" {
					webNeeded = needsWebSearch(snapshot.Messages[i].Content)
					break
				}
			}
		}
		if !webNeeded {
			llmCtx = llm.WithoutHostedTools(llmCtx)
		}
	}
	var answer string
	var err error
	if contextual, ok := answerer.(interface {
		CompleteDialogue(context.Context, []llm.Message, bool) (string, bool, error)
	}); ok {
		answer, private, err = contextual.CompleteDialogue(llmCtx, messages, private)
	} else {
		answer, err = answerer.Complete(llmCtx, messages, false)
	}
	if !e.dialogue().Current(ctx, ticket) {
		return r, context.Canceled
	}
	if err != nil {
		r.Answer = answer
		return r, err
	}
	r.setModelAnswer(answer, useMarkup)
	r.private = private
	if cacheEligible && !private && strings.TrimSpace(r.Answer) != "" {
		e.AnswerCache.putWithWebHint(text, r.Answer, webKnown, webNeeded)
	}
	if isSpeculativeRun(ctx) {
		// Defer committing until EndOfUtt confirms a speculative hit so aborted
		// mid-sentence speculations can never pollute dialogue history.
		return r, nil
	}
	if !e.dialogue().Commit(ctx, ticket, text, r.Answer, private) {
		return Resolution{Route: r.Route}, context.Canceled
	}
	return r, nil
}
func containsOne(text string, needles []string) bool {
	for _, s := range needles {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}
func (e *Engine) SetRouting(cfg RoutingConfig) error {
	p, err := CompileRouting(cfg)
	if err != nil {
		return err
	}
	e.routing.Store(p)
	return nil
}
func (e *Engine) policy() *RoutingPolicy {
	if p := e.routing.Load(); p != nil {
		return p
	}
	return getBuiltInRouting()
}

type RoutingStatus struct {
	Revision          string
	ActiveRules       int
	ClassifierEnabled bool
	DefaultRoute      string
}

func (e *Engine) RoutingStatus() RoutingStatus {
	p := e.policy()
	return RoutingStatus{Revision: p.revision, ActiveRules: len(p.rules), ClassifierEnabled: p.classifierEnabled, DefaultRoute: p.defaultRoute}
}
func (e *Engine) IsRefusal(text string) bool { return e.policy().isRefusal(text) }
func IsRefusal(text string) bool             { return getBuiltInRouting().isRefusal(text) }

// DecideWithWakeWord supplies the same activation tag as a speaker session.
func (e *Engine) DecideWithWakeWord(ctx context.Context, text, word string) RouteDecision {
	if word != "" {
		ctx = context.WithValue(ctx, wakewordTagKey{}, stationWakewordTag(word))
	}
	return e.Decide(ctx, text)
}

func (e *Engine) Decide(ctx context.Context, text string) (decision RouteDecision) {
	ctx, snapshot, ticket := e.dialogue().Start(ctx)
	p := e.policy()
	defer func() {
		// Choose the cloud path before Native can start local progress/TTS.
		if decision.Route == "home" && e.Home == nil {
			decision.Route = "yandex"
			decision.Source = "home_disabled"
		}
		decision.ticket = ticket
		decision.prepared = true
		if decision.Route == "command" {
			decision.handler = p.commands[decision.Command]
		}
	}()
	awaitingHomeReply := snapshot.Route == "home" && e.dialogue().TakeHomeQuestion(ctx, ticket)
	if configvoice.RecoveryAction(text) != "" {
		return RouteDecision{Route: "recovery", Source: "bridge_recovery"}
	}
	if _, ok := configvoice.DiagnosticsCommand(text); ok {
		return RouteDecision{Route: "diagnostics", Source: "bridge_diagnostics"}
	}
	if e.Configuration && configvoice.InConversation(text, snapshot.Messages) {
		return RouteDecision{Route: "llm", Source: "bridge_configuration"}
	}
	if e.AirPlay != nil && airPlayCommand(text) != "" {
		return RouteDecision{Route: "airplay", Source: "airplay"}
	}
	if isRetryCommand(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_retry"}
	}
	if dialogue.IsReset(text) {
		return RouteDecision{Route: "llm", Source: "dialogue_reset"}
	}
	if controller, ok := e.AirPlay.(AirPlayMediaController); ok && airPlayMediaCommand(text) != "" && controller.Active(ctx) {
		return RouteDecision{Route: "airplay", Source: "airplay_media"}
	}
	if e.Playback != nil && playback.Command(text) != "" && e.Playback.Active(ctx) {
		return RouteDecision{Route: "playback", Source: "playback"}
	}
	wakewordTag, _ := ctx.Value(wakewordTagKey{}).(string)
	if d, ok := p.match(text, wakewordTag); ok {
		if d.Route == "llm" && e.Music != nil && e.Music.CanStartMusic(text) {
			d.Route = "music"
		}
		if d.Route == "llm" {
			needMarkup := ShouldUsePerRequestTTSMarkup(text)
			d.ttsMarkupKnown = true
			d.ttsMarkupNeeded = needMarkup
			if !needMarkup {
				if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
					return RouteDecision{Route: "fastpath", Source: "fastpath", fastPathAnswer: ans, hasFastPath: true, ttsMarkupKnown: true}
				}
			}
		}
		return d
	}
	if len(snapshot.Messages) > 0 && (awaitingHomeReply || dialogue.IsFollowup(text)) {
		return RouteDecision{Route: snapshot.Route, Source: "dialogue"}
	}
	if !p.classifierEnabled {
		if p.defaultRoute == "llm" {
			needMarkup := ShouldUsePerRequestTTSMarkup(text)
			if !needMarkup {
				if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
					return RouteDecision{Route: "fastpath", Source: "fastpath", fastPathAnswer: ans, hasFastPath: true, ttsMarkupKnown: true}
				}
			}
			return RouteDecision{Route: p.defaultRoute, Source: "default", ttsMarkupKnown: true, ttsMarkupNeeded: needMarkup}
		}
		return RouteDecision{Route: p.defaultRoute, Source: "default"}
	}
	failed := RouteDecision{Route: p.classifier.OnError, Source: "classifier_error"}
	if e.LLM == nil {
		return failed
	}
	classCtx, cancel := context.WithTimeout(ctx, time.Duration(p.classifier.TimeoutMS)*time.Millisecond)
	defer cancel()
	messages := []llm.Message{{Role: "system", Content: p.classifier.Prompt}}
	messages = append(messages, snapshot.Messages...)
	messages = append(messages, llm.Message{Role: "user", Content: text})
	answer, err := e.LLM.Complete(classCtx, messages, true)
	if err != nil {
		return failed
	}
	var choice struct {
		Route string `json:"route"`
	}
	data := []byte(answer)
	if json.Unmarshal(data, &choice) != nil {
		return failed
	}
	if directRoute(choice.Route) {
		if choice.Route == "llm" {
			needMarkup := ShouldUsePerRequestTTSMarkup(text)
			if !needMarkup {
				if ans, ok := TryFastPath(e.stripModelPrefix(text), e.Timezone, e.FastPathStatus); ok {
					return RouteDecision{Route: "fastpath", Source: "fastpath", fastPathAnswer: ans, hasFastPath: true, ttsMarkupKnown: true}
				}
			}
			return RouteDecision{Route: choice.Route, Source: "classifier", ttsMarkupKnown: true, ttsMarkupNeeded: needMarkup}
		}
		return RouteDecision{Route: choice.Route, Source: "classifier"}
	}
	var command struct {
		Route   string `json:"route"`
		Command string `json:"command"`
	}
	if choice.Route != "command" || json.Unmarshal(data, &command, json.RejectUnknownMembers(true)) != nil || p.classifier.Commands[command.Command] == "" {
		return failed
	}
	return RouteDecision{Route: "command", Command: command.Command, Source: "classifier"}
}
