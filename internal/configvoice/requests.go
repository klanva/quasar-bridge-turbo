// Package configvoice recognizes administration of this Bridge, including
// spellings observed in the speaker's actual ASR transcripts.
package configvoice

import (
	"regexp"
	"strings"
	"sync"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

var (
	reqRegexOnce            sync.Once
	requestRe               *regexp.Regexp
	followupRe              *regexp.Regexp
	modelFollowupRe         *regexp.Regexp
	routingFollowupRe       *regexp.Regexp
	routingMutationFollowup *regexp.Regexp
)

func initRequestRegexes() {
	reqRegexOnce.Do(func() {
		requestRe = regexp.MustCompile(`(?i)(?:(?:quasar|qwazar|quazar)[\s-]*bridge|квазар[\s-]*(?:бридж|блич|брич)|(?:настрой[а-яё]*|конфигурац[а-яё]*|перезапуст[а-яё]*|перезапуск)[\sа-яё]{0,40}(?:мост[а-яё]*|бридж[а-яё]*))`)
		followupRe = regexp.MustCompile(`^(?:а\s+)?(?:(?:расскажи|покажи|перечисли|назови|скажи)\s+)?(?:какие\s+)?(?:у тебя\s+)?(?:есть\s+)?(?:текущие\s+)?(?:настройки|функции|утилиты|инструменты|параметры)(?:\s+(?:сейчас|есть|включены|выключены|доступны|активны|установлены|используются|у тебя))*$`)
		modelFollowupRe = regexp.MustCompile(`^(?:а\s+)?(?:какая|какую)\s+модель(?:\s+(?:сейчас|выбрана|настроена|используется|используешь|у тебя))*$`)
		routingFollowupRe = regexp.MustCompile(`^(?:а\s+)?(?:(?:покажи|перечисли|назови|расскажи)\s+)?(?:какие\s+)?(?:у тебя\s+)?(?:есть\s+)?(?:текущие\s+)?(?:правила|маршруты)(?:\s+(?:сейчас|есть|включены|выключены|доступны|активны|действуют|установлены))*$`)
		routingMutationFollowup = regexp.MustCompile(`^(?:а\s+)?(?:включи|отключи|выключи|удали|измени|поменяй|перемести|передвинь|поставь)\s+(?:это\s+)?правило(?:\s+.*)?$`)
	})
}

func hasBridgeRequestHint(lower string) bool {
	return strings.Contains(lower, "bridge") || strings.Contains(lower, "квазар") || strings.Contains(lower, "мост") || strings.Contains(lower, "бридж")
}

func IsRequest(text string) bool {
	lower := strings.ToLower(text)
	if hasBridgeRequestHint(lower) {
		initRequestRegexes()
		if requestRe.MatchString(text) {
			return true
		}
	}
	return IsRoutingRequest(text)
}

// A request about directing questions is administration, rather than a request
// to execute the weather/home/media example embedded inside that question.
func IsRoutingRequest(text string) bool {
	text = dialogue.Normalize(text)
	if strings.Contains(text, "классификатор") {
		return true
	}
	if (strings.Contains(text, "правил") || strings.Contains(text, "маршрут")) && hasBridgeRequestHint(text) {
		initRequestRegexes()
		if requestRe.MatchString(text) {
			return true
		}
	}
	if strings.Contains(text, "маршрутизац") && (strings.Contains(text, "правил") || strings.Contains(text, "запрос") || strings.Contains(text, "настрой")) {
		return true
	}
	if strings.Contains(text, "маршрут") && (strings.Contains(text, "фраз") || strings.Contains(text, "запрос") || strings.Contains(text, "по умолчанию")) {
		return true
	}
	question := strings.Contains(text, "запрос") || strings.Contains(text, "вопрос")
	direction := strings.Contains(text, "отправля") || strings.Contains(text, "направля") || strings.Contains(text, "передава") || strings.Contains(text, "обрабатыва")
	target := strings.Contains(text, "нейросет") || strings.Contains(text, "яндекс") || strings.Contains(text, "алис") || strings.Contains(text, "home assistant") || strings.Contains(text, "умный дом")
	return question && direction && target
}

func RoutingInConversation(text string, earlier []llm.Message) bool {
	if IsRoutingRequest(text) {
		return true
	}
	return routingFollowupInConversation(text, earlier)
}

func routingFollowupInConversation(text string, earlier []llm.Message) bool {
	if len(earlier) == 0 {
		return false
	}
	text = dialogue.Normalize(text)
	initRequestRegexes()
	if !routingFollowupRe.MatchString(text) && !routingMutationFollowup.MatchString(text) {
		return false
	}
	for i := len(earlier) - 1; i >= 0; i-- {
		if earlier[i].Role != "user" {
			continue
		}
		if IsRoutingRequest(earlier[i].Content) {
			return true
		}
		previous := dialogue.Normalize(earlier[i].Content)
		if !routingFollowupRe.MatchString(previous) && !routingMutationFollowup.MatchString(previous) && !dialogue.IsFollowup(previous) {
			return false
		}
	}
	return false
}

func isFollowup(text string) bool {
	text = strings.Join(strings.Fields(strings.ReplaceAll(dialogue.Normalize(text), ",", " ")), " ")
	switch text {
	case "подробнее", "расскажи подробнее", "а подробнее", "продолжай", "повтори":
		return true
	}
	initRequestRegexes()
	return followupRe.MatchString(text) || modelFollowupRe.MatchString(text)
}

// InConversation receives earlier messages, excluding the current user turn.
// A new unrelated topic stops inheritance; household actions are never captured
// merely because a preceding question concerned Bridge configuration.
func InConversation(text string, earlier []llm.Message) bool {
	if IsRequest(text) {
		return true
	}
	if len(earlier) == 0 {
		return false
	}
	if routingFollowupInConversation(text, earlier) {
		return true
	}
	if !isFollowup(text) {
		return false
	}
	for i := len(earlier) - 1; i >= 0; i-- {
		message := earlier[i]
		if message.Role != "user" {
			continue
		}
		if IsRequest(message.Content) {
			return true
		}
		if !isFollowup(message.Content) && !dialogue.IsFollowup(message.Content) {
			return false
		}
	}
	return false
}
