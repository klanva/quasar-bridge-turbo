package bridge

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/fastpath"
)

var (
	ttsMarkupReqRegexOnce sync.Once

	rePerRequestTTSMarkup *regexp.Regexp
	reNativeWhisperOnly   *regexp.Regexp
	ttsMarkupExclusions   = []string{
		"не голосом", "не шепотом", "не шёпотом", "не с эффектом", "не через мегафон",
		"скажи как ", "скажи, как ", "скажите как ", "скажите, как ",
		"расскажи как ", "расскажи, как ", "расскажите как ", "расскажите, как ",
		"сказать как ", "сказать, как ", "рассказать как ", "рассказать, как ",
	}
	ttsMarkupKeywords = []string{
		"голос", "шёпот", "шепот", "эффект", "мегафон", "мяукань", "звук",
	}

	// Reply pool aliases kept for bridge tests.
	fastRepliesThanks      = fastpath.RepliesThanks
	fastRepliesPraise      = fastpath.RepliesPraise
	fastRepliesHello       = fastpath.RepliesHello
	fastRepliesHelloFormal = fastpath.RepliesHelloFormal
	fastRepliesMorning     = fastpath.RepliesMorning
	fastRepliesDay         = fastpath.RepliesDay
	fastRepliesEvening     = fastpath.RepliesEvening
	fastRepliesCheck       = fastpath.RepliesCheck
	fastRepliesHowAreYou   = fastpath.RepliesHowAreYou
	fastRepliesGoodnight   = fastpath.RepliesGoodnight
	fastRepliesBye         = fastpath.RepliesBye
)

func initTTSMarkupReqRegexes() {
	ttsMarkupReqRegexOnce.Do(func() {
		rePerRequestTTSMarkup = regexp.MustCompile("(?i)" + ttsMarkupRequestPattern)
		reNativeWhisperOnly = regexp.MustCompile("(?i)" + ttsNativeWhisperPattern)
	})
}

// WarmHotPath compiles hot-path regexes concurrently in background goroutines
// after the listener binds so cold start stays near-instant while the first
// voice turn never pays regex compilation latency.
func WarmHotPath() {
	go fastpath.Warm()
	go initSpeechMarkdownRegexes()
	go initSpeechAbbrevRegexes()
	go initSpeechTechRegex()
	go initSpeechUnitRegexes()
	go initWebSearchRegexes()
	go initTTSMarkupReqRegexes()
	go func() {
		initSpeechLinkRegexes()
		_ = getTTSMarkup()
		_ = getAnswerCacheBypass()
	}()
}

// ShouldUsePerRequestTTSMarkup reports whether text explicitly requests a voice,
// sound effect, or specific whisper delivery without being a plain Alice whisper
// command or a how-to/negated question.
func ShouldUsePerRequestTTSMarkup(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	if !containsOne(lower, ttsMarkupKeywords) {
		return false
	}
	initTTSMarkupReqRegexes()
	if reNativeWhisperOnly.MatchString(text) {
		return false
	}
	for _, ex := range ttsMarkupExclusions {
		if strings.Contains(lower, ex) {
			return false
		}
	}
	return rePerRequestTTSMarkup.MatchString(text)
}

// TryFastPath answers high-frequency local queries (exact time/date/weekday,
// simple arithmetic, unit conversions, greetings, and Bridge status) in <1ms
// without hitting the LLM.
func TryFastPath(text string, timezone string, statusFn func() (model string, uptime time.Duration)) (string, bool) {
	return fastpath.Try(text, timezone, statusFn)
}

func tryFastPathAt(text string, timezone string, now time.Time, statusFn func() (model string, uptime time.Duration)) (string, bool) {
	return fastpath.TryAt(text, timezone, now, statusFn)
}

func loadLocationOrMoscow(tz string) *time.Location {
	return fastpath.LoadLocation(tz)
}

func normalizeUnit(raw string) string {
	return fastpath.NormalizeUnit(raw)
}

func normalizeSpokenNumbers(s string) string {
	return fastpath.NormalizeSpokenNumbers(s)
}

func pluralRussian(n int, one, few, many string) string {
	return fastpath.PluralRussian(n, one, few, many)
}

// formatPromptDateLine returns a 24h-stable date stamp appended at the end of
// the system prompt so OpenAI prompt KV-caching stays warm all day (exact time
// queries are already handled in <1ms by TryFastPath).
func formatPromptDateLine(timezone string, now time.Time) string {
	loc := loadLocationOrMoscow(timezone)
	t := now.In(loc)
	weekdaysShort := [...]string{"Вс", "Пн", "Вт", "Ср", "Чт", "Пт", "Сб"}
	return fmt.Sprintf("Сегодня: %s %02d.%02d.%04d.", weekdaysShort[t.Weekday()], t.Day(), int(t.Month()), t.Year())
}

// hasRussianAnaphora reports whether text contains Russian pronouns or
// discourse markers referring back to a prior conversational turn.
func hasRussianAnaphora(text string) bool {
	norm := dialogue.Normalize(text)
	if norm == "" {
		return false
	}
	for _, prefix := range []string{
		"а ", "но ", "и ", "еще ", "подробнее", "почему ", "зачем ", "как это", "что это",
		"а если", "короче", "проще", "повтори", "прибавь", "вычти", "умножь", "раздели",
	} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	fields := strings.Fields(norm)
	for _, w := range fields {
		switch w {
		case "он", "она", "оно", "они", "это", "этот", "эта", "эти", "этого", "этой", "этом",
			"его", "ее", "их", "ему", "ей", "им", "ним", "ней", "ними", "там", "туда", "оттуда",
			"еще", "подробнее", "дальше", "выше", "раньше", "предыдущий", "предыдущем",
			"короче", "проще", "по-другому", "другой", "другую", "другие", "вариант", "варианты",
			"прибавь", "вычти", "умножь", "раздели", "перефразируй", "уточни",
			"отвечай", "говори", "рассказывай", "продолжи", "поясни", "объясни", "подтверди", "проверь":
			return true
		}
	}
	return false
}
