// Sentence boundaries adapted from klanva's quasar-bridge PR #149 (25466ad).
package bridge

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/internal/llm"
	"github.com/skrashevich/quasar-bridge/internal/reply"
	"github.com/skrashevich/quasar-bridge/internal/wire"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	tts "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_generate"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"
)

// Called under n.mu only after forwarding a real Opus packet.
func (p *nativeRequest) noteFirstAudio() {
	if (p.earlyStream || p.earlyAudio) && p.firstSpeechAt.IsZero() {
		p.firstSpeechAt = time.Now()
		if !p.streamStart.IsZero() {
			slog.Info("native_stream_first_audio", "request", p.reqTag(), "elapsed_ms", p.firstSpeechAt.Sub(p.streamStart).Milliseconds())
		}
	}
}

func (n *Native) canStream(p *nativeRequest) bool {
	if !n.streamingTTSEnabled() || n.voice.Offline() || p.offline() {
		return false
	}
	if n.extensions == nil {
		return true
	}
	voices, ok := n.extensions.(interface{ HasTTS() bool })
	return ok && !voices.HasTTS()
}

const (
	firstSentenceMinRunes   = 3
	nextSentenceMinRunes    = 18
	firstClauseMinRunes     = 18
	firstWordFallbackRunes  = 42
	secondClauseMinRunes    = 38
	secondWordFallbackRunes = 70
	nextClauseMinRunes      = 90
	nextWordFallbackRunes   = 140
	earlyKeepaliveInterval  = 4 * time.Second
	defaultTTSWatchdog      = 2500 * time.Millisecond
	whisperReadyWaitCap     = 20 * time.Millisecond
)

// Word-boundary regexes for live web-search intent. Using explicit boundaries
// avoids false positives on static words like "процент", "оценка", "центр",
// "реакция", "транзакция", "за счёт", "найди корень", etc.
var (
	webSearchRegexOnce    sync.Once
	reWebSearchExplicit   *regexp.Regexp
	reWebSearchStaticVeto *regexp.Regexp
	reWebSearchLive       *regexp.Regexp
	reYearToken           *regexp.Regexp
)

func initWebSearchRegexes() {
	webSearchRegexOnce.Do(func() {
		reWebSearchExplicit = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:поищ\p{L}*|погугл\p{L}*|загугл\p{L}*|гугл\p{L}*|ресерч\p{L}*|рес[её]рч\p{L}*|исследован\p{L}*|research\p{L}*|web[\s-]*search|google|look\s+up|в интернете|в сети|на сайте|на ютубе|в телеграме|на вики|на озоне|на вайлдберриз|на авито|на яндекс маркете)(?:$|[^\p{L}\p{N}])`)

		reWebSearchStaticVeto = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			`как (?:работает|устроен\p{L}*|летает|образует\p{L}*|происходит)|` +
			`кто (?:изобр[её]л|написал|открыл|создал|основал)|` +
			`дата (?:рождения|смерти|основания|создания)|` +
			`последн(?:ий|яя|ее|ие) (?:император|царь|король|книга|роман|слово)|` +
			`при скольких градусах|температура (?:кипения|плавления|замерзания)|` +
			`за сч[её]т|` +
			`найд(?:и|ите|ём|ем|и-ка)\s+(?:корень|синоним\p{L}*|антоним\p{L}*|площадь|периметр|производн\p{L}*|рифм\p{L}*|ошибк\p{L}*|значение|сумму|разность|интеграл|гипотенуз\p{L}*)` +
			`)(?:$|[^\p{L}\p{N}])`)

		reWebSearchLive = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			// Lookup verbs ("найди / проверь / узнай / посмотри / глянь / выясни / пробей / зачекай")
			`найд(?:и|ите|и-ка)|найти|провер(?:ь|ьте|ить)|узна(?:й|йте|ть)|выясн(?:и|ите|ить)|посмотр(?:и|ите|еть)|глян(?:ь|ьте)|пробе(?:й|йте)|зачека(?:й|йте)|чекн(?:и|ите)|подскажи (?:где|как доехать|какой сейчас)|сравни(?:\s+цены)?|есть(?:\s+ли)?\s+так(?:ая|ой|ое|ие)|существует\s+ли|что\s+за\s+модел\p{L}*|` +
			// Temporal / recency
			`сегодня|вчера|завтра|сейчас|нынче|текущ\p{L}*|на этой неделе|в этом месяце|в этом году|на днях|недавно|свеж\p{L}*\s+(?:новост|информ|данн|релиз|верси|отзыв|курс|цен|прогноз|сводк|выпуск|обновлен|слух|итог|факт|результат|статистик|тренд)|актуальн\p{L}*|` +
			// News / live status / releases / outages
			`новост\p{L}*|сводк\p{L}*|что нового|что случилось|что произошло|почему не работает|работает ли|упал\p{L}* ли|лежит ли|сбо[йяе]\p{L}*|заблокировали ли|разблокировали ли|открыт\p{L}* ли|` +
			`выход\p{L}* фильма|вышел ли|вышла ли|вышло ли|уже вышел|когда выйдет|когда выходит|дата выхода|анонс\p{L}*|презентаци\p{L}*|релиз\p{L}*|новинк\p{L}*|новая серия|новая модель|последн(?:ие новости|ий релиз|ее обновление|яя версия|яя модель)|` +
			// Prices / markets / shopping / macro
			`курс\p{L}*|доллар\p{L}*|евро|юан\p{L}*|биткоин\p{L}*|крипт\p{L}*|эфириум\p{L}*|котировк\p{L}*|ключев\p{L}* ставк\p{L}*|ставка цб|инфляци\p{L}*|` +
			`акци(?:я|и|й|ю|ями|ях)|цен(?:а|ы|е|у|ой|ах|ник\p{L}*)|скидк\p{L}*|распродаж\p{L}*|сколько стоит|поч[её]м|где\s+(?:можно\s+)?(?:купить|поесть|посмотреть|найти|заказать|поменять|починить)|куда\s+(?:можно\s+)?сходить|до\s+скольк\p{L}*|` +
			// Weather / traffic / transport / local places
			`погод\p{L}*|прогноз\p{L}*|расписан\p{L}*|электричк\p{L}*|рейс\p{L}*|авиабилет\p{L}*|пробк\p{L}*|афиш\p{L}*|билет\p{L}*|концерт\p{L}*|в прокате|ближайш\p{L}*|` +
			`график работы|режим работы|во сколько откры\p{L}*|во сколько закры\p{L}*|адрес\p{L}* (?:магазина|кафе|ресторана|офиса|аптеки|клиники)|номер телефона|` +
			// Sports / awards / current officeholders
			`матч\p{L}*|турнир\p{L}*|чемпионат\p{L}*|лига чемпионов|выиграл\p{L}*|победил\p{L}*|победител\p{L}*|лауреат\p{L}*|кто на первом месте|кто лидирует|какой сч[её]т|сч[её]т в матче|` +
			`кто (?:сейчас )?(?:президент|мэр|премьер|глава|тренер|чемпион|губернатор|директор)|` +
			`оскар\p{L}*|нобелевск\p{L}*|преми[яию]\p{L}*|номинац\p{L}*|` +
			// Calendar / reviews / ratings / charts
			`праздник\p{L}*|какой (?:сегодня )?день|какое (?:сегодня )?число|отзыв\p{L}*|рейтинг\p{L}*|обзор\p{L}*|итог\p{L}* года|итог\p{L}* в |спотифа\p{L}*|spotify|wrapped|чарт\p{L}*|топ(?:[\s-]\d+|ов\p{L}*)?|самы[ейх]\s+популярн\p{L}*|тренд\p{L}*|` +
			// English live triggers
			`today|yesterday|tomorrow|weather|forecast|latest news|breaking news|bitcoin|stock price|who is the president|price of` +
			`)(?:$|[^\p{L}\p{N}])`)

		reYearToken = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(\d{4})(?:$|[^\p{L}\p{N}])`)
	})
}

// needsWebSearch returns true when the query likely requires live/current web data.
// Plain knowledge, explanation, math, translation, and chat queries skip hosted web_search
// overhead for significantly faster TTFT.
func needsWebSearch(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	initWebSearchRegexes()
	lower := strings.ToLower(trimmed)
	if reWebSearchExplicit.MatchString(lower) {
		return true
	}
	if reWebSearchStaticVeto.MatchString(lower) {
		return false
	}
	if reWebSearchLive.MatchString(lower) {
		return true
	}
	if hasASCIIDigit(lower) {
		nowYear := time.Now().Year()
		for _, m := range reYearToken.FindAllStringSubmatch(lower, -1) {
			if len(m) < 2 {
				continue
			}
			if y, err := strconv.Atoi(m[1]); err == nil && y >= nowYear-1 && y <= nowYear+1 {
				return true
			}
		}
	}
	return false
}

var (
	smartSkipRegexOnce     sync.Once
	reSmartStrongLiveVeto  *regexp.Regexp
	reSmartTemporalVeto    *regexp.Regexp
	reSmartQuestionOrLook  *regexp.Regexp
	reSmartPureReaction    *regexp.Regexp
	reSmartTimelessExplain *regexp.Regexp
	reSmartCreativeOrMath  *regexp.Regexp
)

func initSmartSkipRegexes() {
	smartSkipRegexOnce.Do(func() {
		reSmartStrongLiveVeto = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			`поищ\p{L}*|погугл\p{L}*|загугл\p{L}*|гугл\p{L}*|ресерч\p{L}*|исследован\p{L}*|в интернете|в сети|на сайте|озон\p{L}*|вайлдберриз|авито|яндекс маркет\p{L}*|` +
			`новост\p{L}*|сводк\p{L}*|погод\p{L}*|прогноз\p{L}*|курс\p{L}*|доллар\p{L}*|евро|юан\p{L}*|биткоин\p{L}*|крипт\p{L}*|акци(?:я|и|й|ю|ями|ях)|цен(?:а|ы|е|у|ой|ах|ник\p{L}*)|стои(?:т|л|ла|ли)|почем|скидк\p{L}*|распродаж\p{L}*|куп(?:ить|и|лю|им|ят)|прода\p{L}*|лекал\p{L}*|отзыв\p{L}*|рейтинг\p{L}*|обзор\p{L}*|` +
			`работа(?:ет|ют|л|ла|ли)|экскурси\p{L}*|расписан\p{L}*|график|режим работы|открыт\p{L}*|закрыт\p{L}*|до скольк\p{L}*|во сколько|билет\p{L}*|афиш\p{L}*|концерт\p{L}*|матч\p{L}*|турнир\p{L}*|чемпионат\p{L}*|перекрест\p{L}*|` +
			`встретил\p{L}*|встречал\p{L}*|отметил\p{L}*|отпраздновал\p{L}*|попраздновал\p{L}*|знаменитост\p{L}*|зарубежн\p{L}*|салют\p{L}*|фейерверк\p{L}*|пострадал\p{L}*|погиб\p{L}*|живы|ужин\p{L}*|завтрак\p{L}*|шведск\p{L}*|меню|наряд\p{L}*|гост(?:ей|ям|ях|и)|воева\p{L}*|войн\p{L}*|арми\p{L}*|президент\p{L}*|мэр\p{L}*|премьер\p{L}*|губернатор\p{L}*|политик\p{L}*|администрац\p{L}*|день рождени\p{L}*|` +
			`дацан\p{L}*|храм\p{L}*|музе\p{L}*|театр\p{L}*|магазин\p{L}*|кафе|ресторан\p{L}*|аптек\p{L}*|клиник\p{L}*|росси\p{L}*|украин\p{L}*|франци\p{L}*|сша|америк\p{L}*|британ\p{L}*|` +
			`маск\p{L}*|трамп\p{L}*|принц\p{L}*|гарри|уильям\p{L}*|зирис|зиллис|путин\p{L}*|байден\p{L}*|бузов\p{L}*|свифт|` +
			`натур(?:а|ы|у|е)|скай лейк|актуальн\p{L}*|мод(?:е|ы|а)|тренд\p{L}*|в прокате|ближайш\p{L}*` +
			`)(?:$|[^\p{L}\p{N}])`)

		reSmartTemporalVeto = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:сегодня|вчера|завтра|сейчас|недавно|на днях|в этом году|в следующем году|на каникулах|новогодн\p{L}*|этой ночью|числа|выходн\p{L}*)(?:$|[^\p{L}\p{N}])`)

		reSmartQuestionOrLook = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:кто|кого|кому|кем|что|чего|чему|чем|где|куда|откуда|когда|почему|зачем|сколько|какой|какая|какое|какие|каких|чей|чья|чье|чьи|ли|расскажи\p{L}*|скажи\p{L}*|подскажи\p{L}*|найд\p{L}*|провер\p{L}*|узна\p{L}*|посмотр\p{L}*|объясн\p{L}*|покаж\p{L}*)(?:$|[^\p{L}\p{N}])`)

		reSmartPureReaction = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			`да|ага|угу|понятно|ясно|хорошо|ладно|точно|конечно|с удовольствием|спасибо|благодарю|` +
			`ты прав(?:а)?|красотк\p{L}*|золотой|молодец|умница|` +
			`прекрасные дела|отличные дела|хорошие дела|береженого бог бережет|` +
			`очень вкусно|вкусно пахнет|вкусная еда|вкусных блюд|мясо по дижонски|` +
			`отдохнуть|чилить|не покупаю|мои слова|люблю|обожаю` +
			`)(?:$|[^\p{L}\p{N}])`)

		reSmartCreativeOrMath = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			`сочини\p{L}*|придума\p{L}*|напиши\s+(?:стих\p{L}*|сказк\p{L}*|поздравлен\p{L}*|письм\p{L}*|текст\p{L}*)|расскажи\s+(?:анекдот\p{L}*|шутк\p{L}*|сказк\p{L}*)|` +
			`как переводится|переведи|найди\s+(?:корень|синоним\p{L}*|антоним\p{L}*|площадь|периметр|производн\p{L}*|рифм\p{L}*)|` +
			`сколько процентов|сравни два способа|при скольких градусах|температура (?:кипения|плавления|замерзания)|` +
			`дата (?:рождения|смерти) пушкина|кто был последним императором` +
			`)(?:$|[^\p{L}\p{N}])`)

		reSmartTimelessExplain = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(?:` +
			`почему|зачем|как\s+(?:быстро|правильно|лучше|следует|запечь|сварить|приготовить|пожарить|работает|устроен\p{L}*|летает|образует\p{L}*|происходит|выдохнуть|проснуться|уснуть|успокоиться|расслабиться|справиться|научиться)|` +
			`научи|а если|из чего\s+\p{L}+\s+делают|` +
			`что (?:они |это )?(?:значит|означает|означают)` +
			`)(?:$|[^\p{L}\p{N}])`)
	})
}

// skipWebSearchForSmartMode implements a conservative opt-out heuristic for
// SmartWebSearch mode. Defaults to false (KEEPING web_search ON) for any query
// that could need live facts, dates/years, places/stores/brands/products,
// prices/sizes, people/celebrities/politicians, news/events, weather/schedules,
// or unknown/ambiguous entities.
//
// Returns true (strip hosted web_search, saving ~4.4k input tokens and 0.7-5.0s
// TTFT) ONLY for unambiguous zero-search queries:
//   (a) short pure reactions/agreements/compliments/personal banter with no
//       question word or live-fact cue;
//   (b) general timeless science, advice, cooking, breathing, creative writing,
//       math, translation, or word-meaning/etymology queries with zero live cues.
func skipWebSearchForSmartMode(text string, earlier []llm.Message) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	initSmartSkipRegexes()
	norm := strings.ReplaceAll(strings.ToLower(trimmed), "ё", "е")

	// Hard veto: any strong live-web, brand, place, person, news, shopping, or event cue.
	if reSmartStrongLiveVeto.MatchString(norm) {
		return false
	}

	// Creative writing, pure translation, and static math/science are always zero-search.
	if reSmartCreativeOrMath.MatchString(norm) && !reSmartTemporalVeto.MatchString(norm) {
		return true
	}

	// Latin tokens (brands/products/entities) or digits (years/dates/prices/sizes) keep web_search.
	if hasASCIILetter(norm) || hasASCIIDigit(norm) {
		return false
	}

	// (a) Short pure reactions, agreements, compliments, and personal banter without question/lookup words.
	fields := strings.Fields(norm)
	if len(fields) <= 10 && !strings.Contains(trimmed, "?") && !reSmartQuestionOrLook.MatchString(norm) {
		if reSmartPureReaction.MatchString(norm) {
			return true
		}
	}

	// (b) Timeless "почему/зачем/как" science, advice, cooking, breathing, or word-meaning/etymology.
	if reSmartTemporalVeto.MatchString(norm) {
		return false
	}
	if reSmartTimelessExplain.MatchString(norm) {
		// Guard short "а если ..." follow-ups so a live-web conversation stays grounded.
		if strings.HasPrefix(norm, "а если ") && len(earlier) > 0 {
			for i := len(earlier) - 1; i >= 0; i-- {
				if earlier[i].Role == "user" {
					if !skipWebSearchForSmartMode(earlier[i].Content, nil) {
						return false
					}
					break
				}
			}
		}
		return true
	}
	return false
}

var commonAbbrevs = map[string]bool{
	"г": true, "т": true, "д": true, "е": true, "п": true, "см": true, "руб": true,
	"тыс": true, "млн": true, "млрд": true, "ул": true, "кв": true,
	"проф": true, "им": true, "др": true, "пр": true, "стр": true,
	"рис": true, "в": true, "вв": true, "н": true, "э": true,
	"шт": true, "тел": true, "мин": true, "сек": true, "ст": true,
	"гл": true, "напр": true, "табл": true,
	"mr": true, "mrs": true, "ms": true, "dr": true, "st": true,
}

// sentenceSplitter accumulates streaming LLM deltas and emits complete sentences
// suitable for immediate Yandex TTS synthesis.
type sentenceSplitter struct {
	mu      sync.Mutex
	buf     string
	emitted int
	aborted bool
}

// hasStreamingAbortMarkup detects actual SSML (<speaker) or LLM service markup
// (<|, </, fullwidth ｜) without aborting on ordinary math/comparison "<" or "|".
func hasStreamingAbortMarkup(s string) bool {
	if strings.Contains(s, "<|") || strings.Contains(s, "</") || strings.Contains(s, "｜") {
		return true
	}
	if strings.Contains(strings.ToLower(s), "<speaker") {
		return true
	}
	return false
}

// Feed appends a delta and returns any complete sentences ready for TTS.
// If SSML or service markup appears:
//   - before any sentence was emitted: aborts early streaming cleanly (returns nil);
//   - after >=1 sentence was emitted: stops splitting early chunks but retains all
//     remaining text in buf so Flush() returns the complete unsent suffix without truncation.
func (s *sentenceSplitter) Feed(delta string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delta == "" {
		return nil
	}
	if s.aborted {
		if s.emitted > 0 {
			s.buf += delta
		}
		return nil
	}
	// Check both the incoming delta and the joined boundary (e.g. "<" + "speaker").
	tailStart := max(0, len(s.buf)-10)
	if hasStreamingAbortMarkup(s.buf[tailStart:] + delta) {
		s.aborted = true
		if s.emitted > 0 {
			s.buf += delta
		}
		return nil
	}
	s.buf += delta
	var ready []string
	for {
		minRunes := nextSentenceMinRunes
		if s.emitted == 0 {
			minRunes = firstSentenceMinRunes
		}
		idx := findSentenceCutForChunk(s.buf, minRunes, s.emitted)
		if idx <= 0 {
			break
		}
		chunk := strings.TrimSpace(s.buf[:idx])
		s.buf = strings.TrimLeftFunc(s.buf[idx:], unicode.IsSpace)
		if chunk != "" {
			s.emitted++
			ready = append(ready, chunk)
		}
	}
	return ready
}

// hasBuffered reports whether non-whitespace text remains unflushed.
func (s *sentenceSplitter) hasBuffered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(s.buf) != ""
}

// Flush returns any remaining buffered text and marks the splitter done.
func (s *sentenceSplitter) Flush() (remaining string, emittedCount int, aborted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rem := strings.TrimSpace(s.buf)
	s.buf = ""
	return rem, s.emitted, s.aborted
}
// danglingClauseWords are short prepositions/conjunctions where a mid-sentence
// word-boundary split would break natural Russian prosody.
var danglingClauseWords = map[string]bool{
	"в": true, "во": true, "на": true, "с": true, "со": true, "к": true, "ко": true,
	"о": true, "об": true, "обо": true, "у": true, "и": true, "а": true, "но": true,
	"не": true, "ни": true, "по": true, "из": true, "за": true, "от": true, "до": true,
	"для": true, "при": true, "под": true, "над": true, "без": true, "про": true,
	"или": true, "что": true, "как": true, "это": true, "чтобы": true, "чтоб": true,
	"если": true, "когда": true, "где": true, "ли": true, "же": true, "бы": true,
	"через": true, "между": true, "перед": true, "после": true, "около": true,
}

func canSpeakBoundary(part string, slow bool) bool {
	if strings.HasSuffix(part, "\n") {
		return true
	}
	end := strings.TrimSpace(part)
	last, size := utf8.DecodeLastRuneInString(end)
	switch last {
	case '!', '?', '…':
		return true
	case '.':
		return slow && isSafeCyrillicSentenceDot(end, len(end)-size)
	case ',', ';', ':', '—':
		return slow && !isPrecededByDigit(end, len(end)-size)
	}
	return false
}

func sentenceCut(s string, isFirst, slow bool) int {
	minRunes, clauseMin, wordMin := 36, 36, 96
	if isFirst {
		minRunes = 8
		if slow {
			minRunes, clauseMin, wordMin = 6, 22, 54
		}
	}
	return findSentenceCutLimits(s, minRunes, clauseMin, wordMin, isFirst, isFirst)
}

func findSentenceCut(s string, minRunes int, isFirst bool) int {
	chunkIdx := 2
	if isFirst {
		chunkIdx = 0
	}
	return findSentenceCutForChunk(s, minRunes, chunkIdx)
}

func findSentenceCutForChunk(s string, minRunes int, chunkIdx int) int {
	var clauseMin, wordMin int
	switch chunkIdx {
	case 0:
		clauseMin = firstClauseMinRunes
		wordMin = firstWordFallbackRunes
	case 1:
		clauseMin = secondClauseMinRunes
		wordMin = secondWordFallbackRunes
	default:
		clauseMin = nextClauseMinRunes
		wordMin = nextWordFallbackRunes
	}
	return findSentenceCutLimits(s, minRunes, clauseMin, wordMin, chunkIdx == 0, true)
}

func findSentenceCutLimits(s string, minRunes, clauseMin, wordMin int, isFirst, allowClause bool) int {
	runes := 0
	clauseCut := -1
	wordCut := -1
	parenDepth := 0
	bracketDepth := 0
	boldCount := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		next := i + size
		runes++
		switch r {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '*':
			if next < len(s) && s[next] == '*' {
				boldCount++
				i = next + 1
				runes++
				continue
			}
		}
		balanced := parenDepth == 0 && bracketDepth == 0 && boldCount%2 == 0
		if balanced && runes >= minRunes {
			if r == '\n' {
				return next
			}
			if r == '!' || r == '?' || r == '…' {
				end := next
				for end < len(s) {
					nr, nsize := utf8.DecodeRuneInString(s[end:])
					if nr == '.' || nr == '!' || nr == '?' || nr == '…' || nr == '"' || nr == '»' || nr == ')' {
						end += nsize
						continue
					}
					break
				}
				// Exclamation/question/ellipsis are unambiguous sentence endings even at end-of-buffer.
				if end == len(s) {
					return end
				}
				after, _ := utf8.DecodeRuneInString(s[end:])
				if unicode.IsSpace(after) {
					return end
				}
			}
			if r == '.' {
				end := next
				for end < len(s) {
					nr, nsize := utf8.DecodeRuneInString(s[end:])
					if nr == '.' || nr == '!' || nr == '?' || nr == '…' || nr == '"' || nr == '»' || nr == ')' {
						end += nsize
						continue
					}
					break
				}
				if end < len(s) {
					after, _ := utf8.DecodeRuneInString(s[end:])
					if unicode.IsSpace(after) && !isDotFalseBoundary(s, i) {
						return end
					}
				} else if isFirst && balanced && isSafeCyrillicSentenceDot(s, i) {
					// A >=2-letter non-abbreviation Cyrillic word followed by '.' cannot be a domain, decimal, or initial.
					return end
				}
			}
		}
		if allowClause && balanced && runes >= clauseMin && clauseCut < 0 {
			if r == ',' || r == ';' || r == ':' || r == '—' {
				if next < len(s) {
					after, _ := utf8.DecodeRuneInString(s[next:])
					if unicode.IsSpace(after) {
						clauseCut = next
					}
				} else if !isPrecededByDigit(s, i) {
					// Emit clause punctuation immediately at end-of-buffer unless after a digit (e.g. "3,14", "12:30").
					clauseCut = next
				}
			}
		}
		if allowClause && balanced && runes >= wordMin && wordCut < 0 && unicode.IsSpace(r) {
			if !endsWithDanglingWord(s[:i]) && !endsWithBareNumber(s[:i]) {
				wordCut = i
			}
		}
		i = next
	}
	if allowClause && clauseCut > 0 {
		return clauseCut
	}
	if allowClause && wordCut > 0 {
		return wordCut
	}
	return -1
}

func isPrecededByDigit(s string, idx int) bool {
	if idx <= 0 {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:idx])
	return unicode.IsDigit(prev)
}

func endsWithBareNumber(prefix string) bool {
	trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
	if trimmed == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(trimmed)
	return unicode.IsDigit(last)
}

func isClosingBeforeDot(r rune) bool {
	switch r {
	case ']', ')', '»', '"', '\'', '*', '_', '`', '】':
		return true
	}
	return false
}

func skipClosingDelimsBeforeDot(s string, idx int) int {
	for idx > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:idx])
		if r == ']' {
			// Skip inline web citation such as " [1]." or " [12]."
			if open := strings.LastIndexByte(s[:idx], '['); open >= 0 && idx-open <= 6 {
				idx = open
				for idx > 0 {
					sr, ssize := utf8.DecodeLastRuneInString(s[:idx])
					if !unicode.IsSpace(sr) {
						break
					}
					idx -= ssize
				}
				continue
			}
			return idx - size
		}
		if r == '】' {
			if open := strings.LastIndex(s[:idx], "【"); open >= 0 && idx-open <= 64 {
				idx = open
				for idx > 0 {
					sr, ssize := utf8.DecodeLastRuneInString(s[:idx])
					if !unicode.IsSpace(sr) {
						break
					}
					idx -= ssize
				}
				continue
			}
			return idx - size
		}
		if isClosingBeforeDot(r) {
			idx -= size
			continue
		}
		break
	}
	return idx
}

func isSafeCyrillicSentenceDot(s string, dotIdx int) bool {
	if isDotFalseBoundary(s, dotIdx) {
		return false
	}
	start := skipClosingDelimsBeforeDot(s, dotIdx)
	cyrRunes := 0
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:start])
		if !unicode.IsLetter(r) {
			break
		}
		if !unicode.In(r, unicode.Cyrillic) {
			return false
		}
		cyrRunes++
		start -= size
	}
	return cyrRunes >= 2
}

func endsWithDanglingWord(prefix string) bool {
	trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
	if trimmed == "" {
		return true
	}
	start := len(trimmed)
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(trimmed[:start])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' {
			break
		}
		start -= size
	}
	word := strings.ToLower(trimmed[start:])
	if word == "" || utf8.RuneCountInString(word) <= 1 {
		return true
	}
	return danglingClauseWords[word]
}

func isDotFalseBoundary(s string, dotIdx int) bool {
	if dotIdx <= 0 {
		return true
	}
	// Never split decimals or numeric dates ("3.5", "27.12").
	if dotIdx+1 < len(s) {
		nextR, _ := utf8.DecodeRuneInString(s[dotIdx+1:])
		if unicode.IsDigit(nextR) {
			return true
		}
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:dotIdx])
	if unicode.IsDigit(prev) {
		// Allow safe sentence cut after digits ("49. ", "Ему 49. ") while
		// still protecting numbered list prefixes at line start ("1. Первый").
		numStart := dotIdx
		for numStart > 0 {
			r, size := utf8.DecodeLastRuneInString(s[:numStart])
			if !unicode.IsDigit(r) {
				break
			}
			numStart -= size
		}
		if dotIdx-numStart == 1 {
			lineStart := strings.LastIndexByte(s[:numStart], '\n') + 1
			if strings.TrimSpace(s[lineStart:numStart]) == "" {
				return true
			}
		}
		return false
	}
	// Closing markdown, quote, paren, or citation delimiters before '.'
	// (e.g. "**важно**.", "ответ [1].", "[сайт](https://...).") are real endings.
	if isClosingBeforeDot(prev) {
		return false
	}
	// Extract the word immediately preceding the dot.
	start := dotIdx
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:start])
		if !unicode.IsLetter(r) {
			break
		}
		start -= size
	}
	word := s[start:dotIdx]
	if utf8.RuneCountInString(word) <= 1 {
		return true
	}
	return commonAbbrevs[strings.ToLower(word)]
}

// cutSpokenPrefix safely strips an already-spoken prefix even when markdown,
// citations, or whitespace normalized between streaming and final validation,
// preventing duplicate speech delivery on finishDeferred.
func cutSpokenPrefix(raw, spokenPrefix string) (string, bool) {
	if rest, ok := strings.CutPrefix(raw, spokenPrefix); ok {
		return speechText(strings.TrimSpace(rest)), true
	}
	normRaw := strings.Join(strings.Fields(raw), " ")
	normPrefix := strings.Join(strings.Fields(spokenPrefix), " ")
	if rest, ok := strings.CutPrefix(normRaw, normPrefix); ok {
		return speechText(strings.TrimSpace(rest)), true
	}
	spokenRaw := strings.Join(strings.Fields(speechText(raw)), " ")
	spokenPref := strings.Join(strings.Fields(speechText(spokenPrefix)), " ")
	if spokenPref != "" {
		if rest, ok := strings.CutPrefix(spokenRaw, spokenPref); ok {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}
// sendTtsGenerate sends a TtsGenerate event directly without touching n.mu.
func (n *Native) sendTtsGenerate(ctx context.Context, ttsID, text string, whisper bool) error {
	if whisper {
		text = `<speaker is_whisper="true">` + text
	}
	t := &client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{
		Header: &header.TEventHeader{MessageId: ttsID},
		Event: &client.TClientMessage_TEvent_TtsGenerate{TtsGenerate: &tts.TTtsGenerate{
			Text: new(text), Lang: new("ru-RU"), Format: new("audio/opus"),
		}},
	}}}
	b, err := (wire.Frame{Client: t, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	return n.upForTurn(ctx, websocket.MessageBinary, b)
}

func (n *Native) ttsWatchdog() time.Duration {
	if n.ttsWatchdogTimeout > 0 {
		return n.ttsWatchdogTimeout
	}
	return defaultTTSWatchdog
}

// armTTSWatchdog monitors an active TtsGenerate for TtsSpeak arrival; if Yandex
// UniProxy stalls silently beyond the watchdog timeout, cancels the stale ID
// and retries once with a fresh ttsID so the speaker never hangs silently.
func (n *Native) armTTSWatchdog(p *nativeRequest, ttsID, text string, whisper bool) {
	timeout := n.ttsWatchdog()
	if timeout <= 0 || ttsID == "" || strings.TrimSpace(text) == "" {
		return
	}
	n.wg.Go(func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-p.ctx.Done():
			return
		case <-timer.C:
		}
		n.mu.Lock()
		if p.canceled || p.ctx.Err() != nil || p.ttsID != ttsID || p.ttsSpeakID == ttsID || p.ttsRetriedID == ttsID {
			n.mu.Unlock()
			return
		}
		delete(n.tts, ttsID)
		retryID := newID()
		p.ttsID = retryID
		p.ttsRetriedID = retryID
		if p.cueCaptureID == ttsID {
			p.cueCaptureID = retryID
		}
		n.tts[retryID] = p
		n.mu.Unlock()

		slog.Warn("native_tts_watchdog_retry", "request", p.tag, "timeout_ms", timeout.Milliseconds())
		_ = n.sendCancel(p.ctx, ttsID)
		if err := n.sendTtsGenerate(p.ctx, retryID, text, whisper); err != nil {
			p.cancel()
		}
	})
}

// abortOpenStream cleanly closes an opened IsStreaming response (e.g. if the
// first TtsGenerate fails after sendDeferredStart) so Station does not stay
// stuck holding DIALOG_CHANNEL / music ducking until its internal timeout.
func (n *Native) abortOpenStream(p *nativeRequest) {
	_ = n.deferredPart(p, "", "", true)
	n.mu.Lock()
	abortBytes := n.prepareAbortListenLocked(p)
	n.mu.Unlock()
	n.sendAbortListen(p, abortBytes)
}

// waitWhisperReady waits for parallel acoustic whisper detection if active.
// Because whisperStream computes features incrementally (O(1) at EndOfUtt),
// completion takes <1ms; a 20ms safety cap ensures TTS synthesis never stalls.
func (n *Native) waitWhisperReady(p *nativeRequest) {
	n.mu.Lock()
	done := p.whisperDone
	n.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
		return
	case <-p.ctx.Done():
		return
	default:
	}
	timer := time.NewTimer(whisperReadyWaitCap)
	defer timer.Stop()
	select {
	case <-done:
	case <-p.ctx.Done():
	case <-timer.C:
	}
}

func (p *nativeRequest) clearNextTTS(n *Native, id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if p.nextTTSID != id {
		return
	}
	delete(n.tts, id)
	if p.nextTTSStream != 0 {
		delete(n.streams, p.nextTTSStream)
	}
	p.nextTTSID = ""
	p.nextTTSText = ""
	p.nextTTSStream = 0
	p.nextTTSBuf = nil
	p.nextTTSBytes = 0
	p.nextTTSReady = false
	p.nextTTSClosed = false
}

// keepaliveEarlyStream sends periodic empty DeferredAliceResponse heartbeats
// while an early-streamed LLM turn is still generating so maind never hits
// its per-turn timeout on long multi-paragraph answers.
func (n *Native) keepaliveEarlyStream(p *nativeRequest) {
	n.wg.Go(func() {
		ticker := time.NewTicker(earlyKeepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				n.mu.Lock()
				done := p.canceled || p.llmFinished || !p.earlyStream
				n.mu.Unlock()
				if done {
					return
				}
				if err := n.deferredPart(p, "", "", false); err != nil {
					return
				}
			}
		}
	})
}

// enqueueStreamSpeech dispatches or queues a completed LLM sentence for immediate TTS playback.
// Never blocks the caller (OpenAI SSE reader) on WebSocket I/O or progressAudioDone.
func (n *Native) enqueueStreamSpeech(p *nativeRequest, rawChunk string) {
	chunk := strings.TrimSpace(speechText(rawChunk))
	if chunk == "" || strings.Contains(chunk, "<speaker") {
		return
	}
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.soundRequest != nil {
		n.mu.Unlock()
		return
	}
	if !p.streaming {
		p.local = true
		p.streaming = true
		p.earlyStream = true
		p.responseID = newID()
		ttsID := newID()
		p.ttsID = ttsID
		p.ttsInFlight = true
		ready := make(chan struct{})
		p.streamReady = ready
		firstSent := make(chan struct{})
		p.firstTTSSent = firstSent
		n.tts[ttsID] = p
		gated := p.gated
		n.mu.Unlock()

		n.wg.Go(func() {
			defer close(firstSent)
			// Fire WAN sendCancel concurrently with loopback sendDeferredStart +
			// deferredPart while guaranteeing sendCancel completes before sendTtsGenerate on n.up.
			var cancelErrCh chan error
			if gated {
				cancelErrCh = make(chan error, 1)
				n.wg.Go(func() {
					cancelErrCh <- n.sendCancel(p.ctx, p.id)
				})
			} else {
				if n.ack(p) != nil {
					close(ready)
					p.cancel()
					return
				}
			}
			if n.sendDeferredStart(p) != nil {
				close(ready)
				p.cancel()
				return
			}
			if n.deferredPart(p, "", "", false) != nil {
				close(ready)
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			close(ready)
			n.keepaliveEarlyStream(p)
			n.waitWhisperReady(p)
			if cancelErrCh != nil {
				if <-cancelErrCh != nil {
					n.abortOpenStream(p)
					p.cancel()
					return
				}
			}
			n.mu.Lock()
			canceled := p.canceled || p.ctx.Err() != nil
			whisper := p.inputWhisper
			n.mu.Unlock()
			if canceled {
				return
			}
			slog.Info("native_stream_tts_started", "request", p.tag, "chunk_bytes", len(chunk))
			if err := n.sendTtsGenerate(p.ctx, ttsID, chunk, whisper); err != nil {
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			n.armTTSWatchdog(p, ttsID, chunk, whisper)
		})
		return
	}
	if !p.earlyStream {
		// Progress primer already opened the deferred stream.
		// If "а" is still in flight on a cold first turn, pipeline real answer TTS
		// directly into nextTTSID in parallel instead of serializing behind progressAudioDone!
		p.earlyStream = true
		if p.ttsInFlight && p.nextTTSID == "" {
			nextID := newID()
			p.nextTTSID = nextID
			p.nextTTSText = chunk
			n.tts[nextID] = p
			ready := p.streamReady
			n.mu.Unlock()
			n.wg.Go(func() {
				if ready != nil {
					select {
					case <-ready:
					case <-p.ctx.Done():
						p.clearNextTTS(n, nextID)
						return
					}
				}
				n.waitWhisperReady(p)
				n.mu.Lock()
				if p.canceled || p.ctx.Err() != nil || (p.nextTTSID != nextID && p.ttsID != nextID) {
					n.mu.Unlock()
					return
				}
				whisper := p.inputWhisper
				n.mu.Unlock()
				slog.Info("native_stream_tts_pipelined", "request", p.tag, "chunk_bytes", len(chunk))
				if err := n.sendTtsGenerate(p.ctx, nextID, chunk, whisper); err != nil {
					n.mu.Lock()
					promoted := p.ttsID == nextID
					n.mu.Unlock()
					if promoted {
						p.cancel()
					} else {
						p.clearNextTTS(n, nextID)
					}
				}
			})
			return
		}
		if p.ttsInFlight {
			p.ttsQueue = append(p.ttsQueue, chunk)
			n.mu.Unlock()
			return
		}
		// Primer (local or completed "а") already finished; synthesize immediately.
		ttsID := newID()
		p.ttsID = ttsID
		p.ttsInFlight = true
		n.tts[ttsID] = p
		ready := p.streamReady
		n.mu.Unlock()
		n.wg.Go(func() {
			if ready != nil {
				select {
				case <-ready:
				case <-p.ctx.Done():
					return
				}
			}
			n.waitWhisperReady(p)
			n.mu.Lock()
			canceled := p.canceled || p.ctx.Err() != nil
			whisper := p.inputWhisper
			n.mu.Unlock()
			if canceled {
				return
			}
			slog.Info("native_stream_tts_attached", "request", p.tag, "chunk_bytes", len(chunk))
			if err := n.sendTtsGenerate(p.ctx, ttsID, chunk, whisper); err != nil {
				n.abortOpenStream(p)
				p.cancel()
				return
			}
			n.armTTSWatchdog(p, ttsID, chunk, whisper)
		})
		return
	}
	if p.ttsInFlight {
		if p.nextTTSID == "" {
			if p.audioStarted && len(p.ttsQueue) == 0 {
				nextID := newID()
				p.nextTTSID = nextID
				p.nextTTSText = chunk
				n.tts[nextID] = p
				firstSent := p.firstTTSSent
				n.mu.Unlock()
				n.wg.Go(func() {
					n.sendNextTTSAfterFirst(p, firstSent, nextID, chunk)
				})
				return
			}
			if !p.audioStarted {
				p.ttsQueue = append(p.ttsQueue, chunk)
				queuedRunes := 0
				for _, q := range p.ttsQueue {
					queuedRunes += utf8.RuneCountInString(q)
				}
				if queuedRunes >= 25 {
					merged := strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
					nextID := newID()
					p.nextTTSID = nextID
					p.nextTTSText = merged
					n.tts[nextID] = p
					firstSent := p.firstTTSSent
					n.mu.Unlock()
					n.wg.Go(func() {
						n.sendNextTTSAfterFirst(p, firstSent, nextID, merged)
					})
					return
				}
				n.mu.Unlock()
				return
			}
		}
		p.ttsQueue = append(p.ttsQueue, chunk)
		n.mu.Unlock()
		return
	}
	ttsID := newID()
	p.ttsID = ttsID
	p.ttsInFlight = true
	n.tts[ttsID] = p
	ready := p.streamReady
	firstSent := p.firstTTSSent
	n.mu.Unlock()
	n.wg.Go(func() {
		if ready != nil {
			select {
			case <-ready:
			case <-p.ctx.Done():
				return
			}
		}
		if firstSent != nil {
			select {
			case <-firstSent:
			case <-p.ctx.Done():
				return
			}
		}
		n.mu.Lock()
		canceled := p.canceled || p.ctx.Err() != nil
		whisper := p.inputWhisper
		n.mu.Unlock()
		if canceled {
			return
		}
		if err := n.sendTtsGenerate(p.ctx, ttsID, chunk, whisper); err != nil {
			p.cancel()
			return
		}
		n.armTTSWatchdog(p, ttsID, chunk, whisper)
	})
}

func (n *Native) sendNextTTSAfterFirst(p *nativeRequest, firstSent <-chan struct{}, nextID, text string) {
	if firstSent != nil {
		select {
		case <-firstSent:
		case <-p.ctx.Done():
			p.clearNextTTS(n, nextID)
			return
		}
	}
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || (p.nextTTSID != nextID && p.ttsID != nextID) {
		n.mu.Unlock()
		return
	}
	whisper := p.inputWhisper
	n.mu.Unlock()
	if err := n.sendTtsGenerate(p.ctx, nextID, text, whisper); err != nil {
		n.mu.Lock()
		promoted := p.ttsID == nextID
		n.mu.Unlock()
		if promoted {
			p.cancel()
		} else {
			p.clearNextTTS(n, nextID)
		}
	}
}

// finishEarlyStream finalizes a turn whose first sentence(s) already streamed to TTS.
func (n *Native) finishEarlyStream(p *nativeRequest, text, voice, tail string) error {
	n.mu.Lock()
	if p.audioClosed {
		n.mu.Unlock()
		return nil
	}
	ready := p.streamReady
	n.mu.Unlock()
	if ready != nil {
		select {
		case <-ready:
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
	}
	tail = strings.TrimSpace(speechText(tail))
	// Dispatch any remaining tail/queued TTS to Yandex before sending the final
	// deferredPart so synthesis starts immediately while Station receives isLast=true,
	// but keep p.llmFinished=false until deferredPart(isLast=true) completes so a fast
	// final TTS Close cannot emit StreamControl(Close) before DeferredAliceResponse(isLast=true).
	var syncTTSID, syncTTSText string
	var syncWhisper bool
	var asyncNextFirstSent <-chan struct{}
	var asyncNextID, asyncNextText string

	n.serverMu.Lock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil {
		n.mu.Unlock()
		n.serverMu.Unlock()
		return nil
	}
	if tail != "" {
		if p.ttsInFlight {
			if p.nextTTSID == "" {
				var nextText string
				if len(p.ttsQueue) > 0 {
					p.ttsQueue = append(p.ttsQueue, tail)
					nextText = strings.Join(p.ttsQueue, " ")
					p.ttsQueue = nil
				} else {
					nextText = tail
				}
				asyncNextID = newID()
				asyncNextText = nextText
				p.nextTTSID = asyncNextID
				p.nextTTSText = asyncNextText
				n.tts[asyncNextID] = p
				asyncNextFirstSent = p.firstTTSSent
			} else {
				p.ttsQueue = append(p.ttsQueue, tail)
			}
		} else {
			if len(p.ttsQueue) > 0 {
				p.ttsQueue = append(p.ttsQueue, tail)
				tail = strings.Join(p.ttsQueue, " ")
				p.ttsQueue = nil
			}
			syncTTSID = newID()
			syncTTSText = tail
			syncWhisper = p.inputWhisper
			p.ttsID = syncTTSID
			p.ttsInFlight = true
			n.tts[syncTTSID] = p
		}
	} else if len(p.ttsQueue) > 0 {
		merged := strings.Join(p.ttsQueue, " ")
		p.ttsQueue = nil
		if p.ttsInFlight && p.nextTTSID == "" {
			asyncNextID = newID()
			asyncNextText = merged
			p.nextTTSID = asyncNextID
			p.nextTTSText = asyncNextText
			n.tts[asyncNextID] = p
			asyncNextFirstSent = p.firstTTSSent
		} else if !p.ttsInFlight {
			syncTTSID = newID()
			syncTTSText = merged
			syncWhisper = p.inputWhisper
			p.ttsID = syncTTSID
			p.ttsInFlight = true
			n.tts[syncTTSID] = p
		} else {
			p.ttsQueue = append(p.ttsQueue, merged)
		}
	}
	n.mu.Unlock()
	n.serverMu.Unlock()

	if asyncNextID != "" {
		firstSent, nextID, nextText := asyncNextFirstSent, asyncNextID, asyncNextText
		n.wg.Go(func() {
			n.sendNextTTSAfterFirst(p, firstSent, nextID, nextText)
		})
	} else if syncTTSID != "" {
		if err := n.sendTtsGenerate(p.ctx, syncTTSID, syncTTSText, syncWhisper); err != nil {
			return err
		}
		n.armTTSWatchdog(p, syncTTSID, syncTTSText, syncWhisper)
	}

	// Send final card before marking llmFinished so StreamControl(Close) never precedes isLast=true.
	if err := n.deferredPart(p, text, voice, true); err != nil {
		return err
	}
	n.serverMu.Lock()
	n.mu.Lock()
	if p.canceled || p.ctx.Err() != nil || p.audioClosed {
		n.mu.Unlock()
		n.serverMu.Unlock()
		return nil
	}
	p.llmFinished = true
	if p.ttsInFlight || p.nextTTSID != "" || len(p.ttsQueue) > 0 {
		n.mu.Unlock()
		n.serverMu.Unlock()
		return nil
	}
	if !p.audioStarted {
		if n.listenTurn == p {
			n.disarmListenLocked()
		}
		n.mu.Unlock()
		n.serverMu.Unlock()
		reply.Delivered(p.ctx)
		return nil
	}
	p.audioWaiting = false
	p.audioWaitGen++
	p.audioClosed = true
	streamID := p.audioStream
	n.mu.Unlock()

	defer n.serverMu.Unlock()
	end := p.audio.finish()
	if len(end) == 0 {
		// Previous chunk's StreamControl(Close) already flushed the last audio packet
		// with flags=0; emit a 20ms EOS silence page so Station cleanly ends playback.
		end = p.audio.finishSilence()
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, frameAudio(streamID, end)); err != nil {
		return err
	}
	m := &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: &stream.TStreamControl{
		MessageId: p.id, StreamId: int64(streamID),
		Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}},
	}}}
	b, err := (wire.Frame{Server: m, Prefix: []byte("AAPI")}).Marshal()
	if err != nil {
		return err
	}
	if err := n.downForTurn(p.ctx, websocket.MessageBinary, b); err != nil {
		return err
	}
	n.mu.Lock()
	if n.listenTurn == p {
		n.disarmListenLocked()
	}
	n.mu.Unlock()
	reply.Delivered(p.ctx)
	return nil
}
