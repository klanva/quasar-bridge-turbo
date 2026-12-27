package bridge

import (
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

var (
	ttsMarkupReqRegexOnce sync.Once
	fastPathRegexOnce     sync.Once

	rePerRequestTTSMarkup *regexp.Regexp
	reNativeWhisperOnly   *regexp.Regexp
	ttsMarkupExclusions   = []string{
		"не голосом", "не шепотом", "не шёпотом", "не с эффектом", "не через мегафон",
		"скажи как ", "скажи, как ", "скажите как ", "скажите, как ",
		"расскажи как ", "расскажи, как ", "расскажите как ", "расскажите, как ",
		"сказать как ", "сказать, как ", "рассказать как ", "рассказать, как ",
	}

	reFastTimeQuery *regexp.Regexp
	reFastDateQuery *regexp.Regexp
	reFastYearQuery *regexp.Regexp
	reFastGreeting  *regexp.Regexp
	reFastGoodbye   *regexp.Regexp
	reFastThanks    *regexp.Regexp
	reFastStatus    *regexp.Regexp
	reFastCoin      *regexp.Regexp
	reFastDice      *regexp.Regexp
	reFastRandRange *regexp.Regexp
	reFastUnitConv  *regexp.Regexp

	reFastMathPrefix *regexp.Regexp
	reFastSqrt       *regexp.Regexp
	reFastPercent    *regexp.Regexp
	reFastBinary     *regexp.Regexp

	ttsMarkupKeywords = []string{
		"голос", "шёпот", "шепот", "эффект", "мегафон", "мяукань", "звук",
	}

	tzLocationCache sync.Map // map[string]*time.Location

	fastReplyMu   sync.Mutex
	fastReplyLast = map[string]int{}

	fastRepliesThanks = []string{
		"Всегда рада помочь!",
		"Не за что, обращайтесь!",
		"На здоровье! Если что — я рядом.",
		"С удовольствием!",
		"Обращайся в любое время!",
		"Всегда к твоим услугам!",
		"Рада, что пригодилось!",
		"Пустяки, спрашивай ещё!",
		"Была рада выручить!",
		"Не стоит благодарности!",
	}
	fastRepliesPraise = []string{
		"Спасибо, приятно слышать!",
		"Стараюсь!",
		"Рада, что понравилось!",
		"Держим планку!",
		"Спасибо! Чем ещё помочь?",
		"Ура, рада стараться!",
	}
	fastRepliesHello = []string{
		"Привет! Чем помочь?",
		"Привет! Слушаю тебя.",
		"Приветик! Что расскажешь или спросишь?",
		"Привет! Я на связи, спрашивай.",
		"Здравствуй! Чем займёмся?",
	}
	fastRepliesHelloFormal = []string{
		"Здравствуйте! Чем помочь?",
		"Здравствуйте! Слушаю вас.",
		"Добрый день! Я на связи, спрашивайте.",
		"Здравствуйте! Рада слышать, чем могу помочь?",
	}
	fastRepliesMorning = []string{
		"Доброе утро! Чем помочь?",
		"Доброе утро! Хорошего начала дня. Что подскажем?",
		"С добрым утром! Слушаю тебя.",
	}
	fastRepliesDay = []string{
		"Добрый день! Чем помочь?",
		"Добрый день! Слушаю тебя.",
		"День добрый! Чем займёмся?",
	}
	fastRepliesEvening = []string{
		"Добрый вечер! Чем помочь?",
		"Добрый вечер! Как проходит день?",
		"Вечер добрый! Слушаю тебя.",
	}
	fastRepliesCheck = []string{
		"Да, я на связи! Чем помочь?",
		"Тут, слушаю тебя!",
		"Слышу отлично! Что нужно?",
		"На месте и готова помогать.",
	}
	fastRepliesHowAreYou = []string{
		"Отлично, работаю на полной скорости! А у тебя как?",
		"Всё супер, готова к любым вопросам!",
		"Замечательно! Чем помочь?",
		"Бодрее некуда! Что расскажешь?",
	}
	fastRepliesGoodnight = []string{
		"Спокойной ночи! Сладких снов.",
		"Доброй ночи! Отдыхай хорошо.",
		"Спокойной ночи! Увидимся завтра.",
	}
	fastRepliesBye = []string{
		"Пока! Если что — я всегда на связи.",
		"До встречи! Хорошего дня.",
		"До свидания! Зови, как понадоблюсь.",
	}
)

func pickFastReply(category string, variants []string) string {
	if len(variants) == 0 {
		return ""
	}
	if len(variants) == 1 {
		return variants[0]
	}
	fastReplyMu.Lock()
	defer fastReplyMu.Unlock()
	last, hasLast := fastReplyLast[category]
	idx := rand.IntN(len(variants))
	if hasLast && idx == last {
		idx = (idx + 1 + rand.IntN(len(variants)-1)) % len(variants)
	}
	fastReplyLast[category] = idx
	return variants[idx]
}

func initTTSMarkupReqRegexes() {
	ttsMarkupReqRegexOnce.Do(func() {
		rePerRequestTTSMarkup = regexp.MustCompile("(?i)" + ttsMarkupRequestPattern)
		reNativeWhisperOnly = regexp.MustCompile("(?i)" + ttsNativeWhisperPattern)
	})
}

func initFastPathRegexes() {
	fastPathRegexOnce.Do(func() {
		reFastTimeQuery = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:(?:скажи|подскажи|назови)[,\s]+(?:(?:точное|текущее|сейчас)\s+)?время|(?:(?:скажи|подскажи|назови)[,\s]+)?(?:который\s+(?:сейчас\s+)?час|сколько\s+(?:сейчас\s+)?врем(?:ени|я)|какое\s+(?:сейчас\s+)?время|текущее\s+время|время\s+сейчас))(?:\s+(?:в\s+(?:москве|санкт[-\s]петербурге|питере|спб)|по\s+москве|сейчас))?[,\s!?.\p{P}]*$`)
		reFastDateQuery = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:скажи|подскажи|назови)?[,\s]*(?:какое\s+(?:сегодня\s+)?число|какая\s+(?:сегодня\s+)?дата|какой\s+(?:сегодня\s+)?день(?:\s+недели)?)[,\s!?.\p{P}]*$`)
		reFastYearQuery = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:скажи|подскажи|назови)?[,\s]*(?:какой\s+(?:сейчас\s+|нынешний\s+|текущий\s+)?год|сколько\s+дней\s+(?:осталось\s+)?до\s+нового\s+года)[,\s!?.\p{P}]*$`)
		reFastGreeting = regexp.MustCompile(`(?i)^(?:алиса[,\s!?.\p{P}]+)?(привет|приветик|здравствуй|здравствуйте|доброе\s+утро|добрый\s+день|добрый\s+вечер|хай|йоу|здорово|ты\s+тут|ты\s+здесь|ты\s+слышишь|проверка\s+связи|тест\s+связи|как\s+дела|как\s+ты)[,\s!?.\p{P}]*$`)
		reFastGoodbye = regexp.MustCompile(`(?i)^(?:алиса[,\s!?.\p{P}]+)?(спокойной\s+ночи|доброй\s+ночи|сладких\s+снов|пока|до\s+свидания|до\s+встречи)[,\s!?.\p{P}]*$`)
		reFastThanks = regexp.MustCompile(`(?i)^(?:алиса[,\s!?.\p{P}]+)?(?:большое\s+спасибо|спасибо\s+большое|спасибо|благодарю|молодец|красава|отлично|супер|круто)[,\s!?.\p{P}]*$`)
		reFastStatus = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:статус\s+(?:бриджа|моста|quasar[\s-]*bridge|квазар[\s-]*(?:бриджа|моста))|какая\s+(?:сейчас\s+)?модель(?:\s+(?:сейчас|используется|стоит|активна))?|сколько\s+работает\s+(?:бридж|мост)|время\s+работы\s+(?:бриджа|моста))[,\s!?.\p{P}]*$`)
		reFastCoin = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:подбрось|брось|кинь)\s+монетк(?:у|ой)|^(?:алиса[,\s]+)?ор[её]л\s+или\s+решка[,\s!?.\p{P}]*$`)
		reFastDice = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:брось|кинь|подбрось)\s+(?:игральный\s+)?кубик[,\s!?.\p{P}]*$`)
		reFastRandRange = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:назови|выбери|скажи|загадай)?[,\s]*(?:случайное\s+)?число\s+от\s+(-?\d+)\s+до\s+(-?\d+)[,\s!?.\p{P}]*$`)
		reFastUnitConv = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:переведи|конвертируй|сколько\s+будет)?[,\s]*(-?\d+(?:[.,]\d+)?)\s*(°?\s*[fc]|градус\p{L}*\s+(?:фаренгейт\p{L}*|цельси\p{L}*)|фаренгейт\p{L}*|цельси\p{L}*|мил(?:я|и|ь)|км|километр\p{L}*|фут(?:а|ы|ов)?|дюйм(?:а|ы|ов)?|мм|миллиметр\p{L}*|см|сантиметр\p{L}*|метр(?:а|ы|ов)?|м|фунт(?:а|ы|ов)?|унци(?:я|и|й)|кг|килограмм\p{L}*|грамм(?:а|ы|ов)?|г)\s+(?:в|это\s+сколько\s+в)\s+(°?\s*[fc]|градус\p{L}*\s+(?:фаренгейт\p{L}*|цельси\p{L}*)|фаренгейт\p{L}*|цельси\p{L}*|мил(?:я|и|ь|ях)|км|километр\p{L}*|фут(?:а|ы|ов|ах)?|дюйм(?:а|ы|ов|ах)?|мм|миллиметр\p{L}*|см|сантиметр\p{L}*|метр(?:а|ы|ов|ах)?|м|фунт(?:а|ы|ов|ах)?|унци(?:я|и|й|ях)|кг|килограмм\p{L}*|грамм(?:а|ы|ов|ах)?|г)[,\s!?.\p{P}]*$`)
		reFastMathPrefix = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:сколько\s+будет|посчитай(?:те)?|вычисли(?:те)?|чему\s+рав(?:ен|но|на)|найди)\s+`)
		reFastSqrt = regexp.MustCompile(`(?i)^(?:квадратный\s+)?корень\s+(?:из\s+)?(-?\d+(?:[.,]\d+)?)$`)
		reFastPercent = regexp.MustCompile(`(?i)^(-?\d+(?:[.,]\d+)?)\s*(?:%|процент(?:а|ов)?)\s+от\s+(-?\d+(?:[.,]\d+)?)$`)
		reFastBinary = regexp.MustCompile(`(?i)^(-?\d+(?:[.,]\d+)?)\s*(\+|-|−|\*|×|х|x|/|÷|плюс|минус|умножить\s+на|умнож(?:ь|ить)\s+на|на|разделить\s+на|поделить\s+на|делить\s+на)\s+(-?\d+(?:[.,]\d+)?)$`)
	})
}

// WarmHotPath compiles hot-path regexes concurrently in background goroutines
// after the listener binds so cold start stays near-instant while the first
// voice turn never pays regex compilation latency.
func WarmHotPath() {
	go initFastPathRegexes()
	go initSpeechMarkdownRegexes()
	go initSpeechAbbrevRegexes()
	go initSpeechTechRegex()
	go initSpeechUnitRegexes()
	go func() {
		initSpeechLinkRegexes()
		_ = getTTSMarkup()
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

var (
	fastGreetingHints = []string{"привет", "здравствуй", "добр", "хай", "йоу", "здорово", "ты тут", "ты здесь", "ты слышишь", "проверка связи", "тест связи", "как дела", "как ты"}
	fastThanksHints   = []string{"спасибо", "благодарю", "молодец", "красава", "отлично", "супер", "круто"}
	fastGoodbyeHints  = []string{"ночи", "снов", "пока", "свидания", "встречи"}
	fastStatusHints   = []string{"бридж", "мост", "bridge", "модел"}
	fastDateHints     = []string{"число", "дата", "день"}
	fastMathHints     = []string{"корень", "%", "процент", "+", "-", "−", "*", "×", "х", "x", "/", "÷", "плюс", "минус", "умнож", " на ", "делить"}
)

// TryFastPath answers high-frequency local queries (exact time/date/weekday,
// simple arithmetic, and Bridge status) in <1ms without hitting the LLM.
func TryFastPath(text string, timezone string, statusFn func() (model string, uptime time.Duration)) (string, bool) {
	return tryFastPathAt(text, timezone, time.Now(), statusFn)
}

func tryFastPathAt(text string, timezone string, now time.Time, statusFn func() (model string, uptime time.Duration)) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	if containsOne(lower, fastGreetingHints) {
		initFastPathRegexes()
		if m := reFastGreeting.FindStringSubmatch(trimmed); m != nil {
			phrase := strings.Join(strings.Fields(strings.ToLower(m[1])), " ")
			switch phrase {
			case "привет", "приветик", "хай", "йоу", "здорово":
				return pickFastReply("hello", fastRepliesHello), true
			case "здравствуй", "здравствуйте":
				return pickFastReply("hello_formal", fastRepliesHelloFormal), true
			case "доброе утро":
				return pickFastReply("morning", fastRepliesMorning), true
			case "добрый день":
				return pickFastReply("day", fastRepliesDay), true
			case "добрый вечер":
				return pickFastReply("evening", fastRepliesEvening), true
			case "ты тут", "ты здесь", "ты слышишь", "проверка связи", "тест связи":
				return pickFastReply("check", fastRepliesCheck), true
			case "как дела", "как ты":
				return pickFastReply("howareyou", fastRepliesHowAreYou), true
			}
		}
	}
	if containsOne(lower, fastThanksHints) {
		initFastPathRegexes()
		if reFastThanks.MatchString(trimmed) {
			if strings.Contains(lower, "спасибо") || strings.Contains(lower, "благодарю") {
				return pickFastReply("thanks", fastRepliesThanks), true
			}
			return pickFastReply("praise", fastRepliesPraise), true
		}
	}
	if containsOne(lower, fastGoodbyeHints) {
		initFastPathRegexes()
		if m := reFastGoodbye.FindStringSubmatch(trimmed); m != nil {
			phrase := strings.Join(strings.Fields(strings.ToLower(m[1])), " ")
			if strings.Contains(phrase, "ночи") || strings.Contains(phrase, "снов") {
				return pickFastReply("goodnight", fastRepliesGoodnight), true
			}
			return pickFastReply("bye", fastRepliesBye), true
		}
	}
	if strings.Contains(lower, "монетк") || strings.Contains(lower, "решк") {
		initFastPathRegexes()
		if reFastCoin.MatchString(trimmed) {
			if rand.IntN(2) == 0 {
				return "Выпал орёл.", true
			}
			return "Выпала решка.", true
		}
	}
	if strings.Contains(lower, "кубик") {
		initFastPathRegexes()
		if reFastDice.MatchString(trimmed) {
			roll := 1 + rand.IntN(6)
			return fmt.Sprintf("Выпало %s.", cardinalRussian(roll, false)), true
		}
	}
	var normalizedNumbers string
	normalizedReady := false
	getNormalized := func() string {
		if !normalizedReady {
			normalizedNumbers = normalizeSpokenNumbers(trimmed)
			normalizedReady = true
		}
		return normalizedNumbers
	}
	if strings.Contains(lower, "число") {
		initFastPathRegexes()
		if m := reFastRandRange.FindStringSubmatch(getNormalized()); m != nil {
			lo, err1 := strconv.Atoi(m[1])
			hi, err2 := strconv.Atoi(m[2])
			if err1 == nil && err2 == nil {
				if lo > hi {
					lo, hi = hi, lo
				}
				if hi-lo <= 1_000_000_000 {
					val := lo + rand.IntN(hi-lo+1)
					return fmt.Sprintf("Выпало число %d.", val), true
				}
			}
		}
	}
	if containsOne(lower, fastStatusHints) {
		initFastPathRegexes()
		if reFastStatus.MatchString(trimmed) {
			if statusFn == nil {
				return "", false
			}
			model, uptime := statusFn()
			if strings.TrimSpace(model) == "" {
				model = "не задана"
			}
			return fmt.Sprintf("Мост работает %s, активная модель — %s.", formatUptimeRussian(uptime), model), true
		}
	}
	if strings.Contains(lower, "врем") || strings.Contains(lower, "час") {
		initFastPathRegexes()
		if reFastTimeQuery.MatchString(trimmed) {
			loc := loadLocationOrMoscow(timezone)
			t := now.In(loc)
			return formatTimeRussian(t), true
		}
	}
	if containsOne(lower, fastDateHints) {
		initFastPathRegexes()
		if reFastDateQuery.MatchString(trimmed) {
			loc := loadLocationOrMoscow(timezone)
			t := now.In(loc)
			return formatDateRussian(t), true
		}
	}
	if strings.Contains(lower, "год") {
		initFastPathRegexes()
		if reFastYearQuery.MatchString(trimmed) {
			loc := loadLocationOrMoscow(timezone)
			t := now.In(loc)
			if strings.Contains(lower, "нового года") {
				nextNY := time.Date(t.Year()+1, time.January, 1, 0, 0, 0, 0, loc)
				today := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
				days := int(nextNY.Sub(today).Hours() / 24)
				return fmt.Sprintf("До Нового года %d %s.", days, pluralRussian(days, "день", "дня", "дней")), true
			}
			return fmt.Sprintf("Сейчас %d год.", t.Year()), true
		}
	}
	if strings.Contains(lower, " в ") {
		if ans, ok := tryFastUnitConversion(getNormalized()); ok {
			return ans, true
		}
	}
	if containsOne(lower, fastMathHints) {
		if ans, ok := tryFastMath(trimmed); ok {
			return ans, true
		}
	}
	return "", false
}

func loadLocationOrMoscow(tz string) *time.Location {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = "Europe/Moscow"
	}
	if cached, ok := tzLocationCache.Load(tz); ok {
		return cached.(*time.Location)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.FixedZone("MSK", 3*3600)
	}
	tzLocationCache.Store(tz, loc)
	return loc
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

func formatTimeRussian(t time.Time) string {
	h, m := t.Hour(), t.Minute()
	hWords := cardinalRussian(h, false)
	hUnit := pluralRussian(h, "час", "часа", "часов")
	if m == 0 {
		return fmt.Sprintf("Сейчас ровно %s %s.", hWords, hUnit)
	}
	mWords := cardinalRussian(m, true)
	mUnit := pluralRussian(m, "минута", "минуты", "минут")
	return fmt.Sprintf("Сейчас %s %s %s %s.", hWords, hUnit, mWords, mUnit)
}

func formatDateRussian(t time.Time) string {
	weekdays := [...]string{"воскресенье", "понедельник", "вторник", "среда", "четверг", "пятница", "суббота"}
	monthsGen := [...]string{"", "января", "февраля", "марта", "апреля", "мая", "июня", "июля", "августа", "сентября", "октября", "ноября", "декабря"}
	return fmt.Sprintf("Сегодня %s, %s %s.", weekdays[t.Weekday()], ordinalDayNeuter(t.Day()), monthsGen[t.Month()])
}

func formatUptimeRussian(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalMin := int(d.Minutes())
	if totalMin < 1 {
		secs := int(d.Seconds())
		return fmt.Sprintf("%s %s", cardinalRussian(secs, true), pluralRussian(secs, "секунду", "секунды", "секунд"))
	}
	days := totalMin / (24 * 60)
	hours := (totalMin % (24 * 60)) / 60
	mins := totalMin % 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", days, pluralRussian(days, "день", "дня", "дней")))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", hours, pluralRussian(hours, "час", "часа", "часов")))
	}
	if mins > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%d %s", mins, pluralRussian(mins, "минуту", "минуты", "минут")))
	}
	return strings.Join(parts, " ")
}

func pluralRussian(n int, one, few, many string) string {
	if n < 0 {
		n = -n
	}
	mod100 := n % 100
	if mod100 >= 11 && mod100 <= 14 {
		return many
	}
	switch n % 10 {
	case 1:
		return one
	case 2, 3, 4:
		return few
	default:
		return many
	}
}

func cardinalRussian(n int, feminine bool) string {
	if n == 0 {
		return "ноль"
	}
	if n < 0 {
		return "минус " + cardinalRussian(-n, feminine)
	}
	if n >= 100 {
		return strconv.Itoa(n)
	}
	onesMasc := [...]string{"", "один", "два", "три", "четыре", "пять", "шесть", "семь", "восемь", "девять", "десять", "одиннадцать", "двенадцать", "тринадцать", "четырнадцать", "пятнадцать", "шестнадцать", "семнадцать", "восемнадцать", "девятнадцать"}
	onesFem := [...]string{"", "одна", "две", "три", "четыре", "пять", "шесть", "семь", "восемь", "девять", "десять", "одиннадцать", "двенадцать", "тринадцать", "четырнадцать", "пятнадцать", "шестнадцать", "семнадцать", "восемнадцать", "девятнадцать"}
	tens := [...]string{"", "", "двадцать", "тридцать", "сорок", "пятьдесят", "шестьдесят", "семьдесят", "восемьдесят", "девяносто"}
	if n < 20 {
		if feminine {
			return onesFem[n]
		}
		return onesMasc[n]
	}
	t, o := n/10, n%10
	if o == 0 {
		return tens[t]
	}
	if feminine {
		return tens[t] + " " + onesFem[o]
	}
	return tens[t] + " " + onesMasc[o]
}

func ordinalDayNeuter(day int) string {
	days := [...]string{
		"", "первое", "второе", "третье", "четвёртое", "пятое", "шестое", "седьмое", "восьмое", "девятое", "десятое",
		"одиннадцатое", "двенадцатое", "тринадцатое", "четырнадцатое", "пятнадцатое", "шестнадцатое", "семнадцатое", "восемнадцатое", "девятнадцатое", "двадцатое",
		"двадцать первое", "двадцать второе", "двадцать третье", "двадцать четвёртое", "двадцать пятое", "двадцать шестое", "двадцать седьмое", "двадцать восьмое", "двадцать девятое", "тридцатое",
		"тридцать первое",
	}
	if day >= 1 && day < len(days) {
		return days[day]
	}
	return strconv.Itoa(day)
}

var spokenNumberWords = map[string]string{
	"ноль": "0", "нуль": "0", "один": "1", "одна": "1", "два": "2", "две": "2", "три": "3", "четыре": "4",
	"пять": "5", "шесть": "6", "семь": "7", "восемь": "8", "девять": "9", "десять": "10",
	"одиннадцать": "11", "двенадцать": "12", "тринадцать": "13", "четырнадцать": "14", "пятнадцать": "15",
	"шестнадцать": "16", "семнадцать": "17", "восемнадцать": "18", "девятнадцать": "19",
	"двадцать": "20", "тридцать": "30", "сорок": "40", "пятьдесят": "50", "шестьдесят": "60",
	"семьдесят": "70", "восемьдесят": "80", "девяносто": "90", "сто": "100", "двести": "200",
	"триста": "300", "четыреста": "400", "пятьсот": "500", "шестьсот": "600", "семьсот": "700",
	"восемьсот": "800", "девятьсот": "900", "тысяча": "1000", "тысячи": "1000", "тысяч": "1000",
}

func normalizeSpokenNumbers(s string) string {
	// Zero-alloc fast check: scan space-separated tokens before building output.
	hasAny := false
	for word := range strings.FieldsSeq(s) {
		if _, ok := spokenNumberWords[strings.ToLower(word)]; ok {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return s
	}
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		w := strings.ToLower(fields[i])
		if val, ok := spokenNumberWords[w]; ok {
			n, _ := strconv.Atoi(val)
			// Handle "две тысячи ..." / "три тысячи ...".
			if n >= 2 && n <= 9 && i+1 < len(fields) {
				nextW := strings.ToLower(fields[i+1])
				if nextW == "тысячи" || nextW == "тысяч" {
					n *= 1000
					i++
				}
			}
			// Combine multi-word numbers like "двадцать пять", "сто двадцать", "две тысячи двадцать шесть".
			for i+1 < len(fields) {
				nextVal, ok2 := spokenNumberWords[strings.ToLower(fields[i+1])]
				if !ok2 {
					break
				}
				n2, _ := strconv.Atoi(nextVal)
				if (n >= 1000 && n%1000 == 0 && n2 > 0 && n2 < 1000) ||
					(n >= 100 && n%100 == 0 && n2 > 0 && n2 < 100) ||
					(n >= 20 && n%10 == 0 && n%100 >= 20 && n2 > 0 && n2 < 10) {
					n += n2
					i++
					continue
				}
				break
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		out = append(out, fields[i])
	}
	return strings.Join(out, " ")
}

func tryFastMath(text string) (string, bool) {
	initFastPathRegexes()
	cleaned := strings.TrimSpace(text)
	cleaned = strings.TrimRight(cleaned, " ?!.")
	hadPrefix := false
	if loc := reFastMathPrefix.FindStringIndex(cleaned); loc != nil {
		cleaned = strings.TrimSpace(cleaned[loc[1]:])
		hadPrefix = true
	}
	if cleaned == "" {
		return "", false
	}
	// Replace spoken numbers only if the phrase already looks mathematical.
	normalized := normalizeSpokenNumbers(cleaned)

	if m := reFastSqrt.FindStringSubmatch(normalized); m != nil {
		v, err := parseMathFloat(m[1])
		if err != nil {
			return "", false
		}
		if v < 0 {
			return "Квадратный корень из отрицательного числа не определён в вещественных числах.", true
		}
		return formatMathResult(math.Sqrt(v)), true
	}
	if m := reFastPercent.FindStringSubmatch(normalized); m != nil {
		p, err1 := parseMathFloat(m[1])
		base, err2 := parseMathFloat(m[2])
		if err1 != nil || err2 != nil {
			return "", false
		}
		return formatMathResult(base * p / 100.0), true
	}
	if m := reFastBinary.FindStringSubmatch(normalized); m != nil {
		op := strings.ToLower(strings.Join(strings.Fields(m[2]), " "))
		// Avoid false positives on non-math like "5 на 5" without a math prefix.
		if op == "на" && !hadPrefix {
			return "", false
		}
		a, err1 := parseMathFloat(m[1])
		b, err2 := parseMathFloat(m[3])
		if err1 != nil || err2 != nil {
			return "", false
		}
		switch op {
		case "+", "плюс":
			return formatMathResult(a + b), true
		case "-", "−", "минус":
			return formatMathResult(a - b), true
		case "*", "×", "х", "x", "умножить на", "умножь на", "на":
			return formatMathResult(a * b), true
		case "/", "÷", "разделить на", "поделить на", "делить на":
			if b == 0 {
				return "На ноль делить нельзя.", true
			}
			return formatMathResult(a / b), true
		}
	}
	return "", false
}

func normalizeUnit(raw string) string {
	u := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "°")))
	switch {
	case u == "f" || strings.Contains(u, "фаренгейт"):
		return "f"
	case u == "c" || strings.Contains(u, "цельси"):
		return "c"
	case u == "мм" || strings.HasPrefix(u, "миллиметр"):
		return "mm"
	case u == "миля" || u == "мили" || u == "миль" || u == "милях":
		return "mi"
	case u == "км" || strings.HasPrefix(u, "километр"):
		return "km"
	case strings.HasPrefix(u, "фут"):
		return "ft"
	case strings.HasPrefix(u, "дюйм"):
		return "in"
	case u == "см" || strings.HasPrefix(u, "сантиметр"):
		return "cm"
	case u == "м" || strings.HasPrefix(u, "метр"):
		return "m"
	case strings.HasPrefix(u, "фунт"):
		return "lb"
	case strings.HasPrefix(u, "унц"):
		return "oz"
	case u == "кг" || strings.HasPrefix(u, "килограмм"):
		return "kg"
	case u == "г" || strings.HasPrefix(u, "грамм"):
		return "g"
	}
	return ""
}

func formatConverted(val float64, one, few, many string) string {
	rounded := math.Round(val*100) / 100
	intRounded := math.Round(rounded)
	if math.Abs(rounded-intRounded) < 1e-6 && math.Abs(intRounded) < 1e12 {
		n := int(intRounded)
		return fmt.Sprintf("Это %d %s.", n, pluralRussian(n, one, few, many))
	}
	s := strconv.FormatFloat(rounded, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	s = strings.ReplaceAll(s, ".", ",")
	return fmt.Sprintf("Это примерно %s %s.", s, few)
}

func tryFastUnitConversion(text string) (string, bool) {
	initFastPathRegexes()
	m := reFastUnitConv.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	val, err := parseMathFloat(m[1])
	if err != nil {
		return "", false
	}
	from := normalizeUnit(m[2])
	to := normalizeUnit(m[3])
	if from == "" || to == "" || from == to {
		return "", false
	}
	switch from + "->" + to {
	case "f->c":
		return formatConverted((val-32)*5.0/9.0, "градус Цельсия", "градуса Цельсия", "градусов Цельсия"), true
	case "c->f":
		return formatConverted(val*9.0/5.0+32, "градус Фаренгейта", "градуса Фаренгейта", "градусов Фаренгейта"), true
	case "mi->km":
		return formatConverted(val*1.609344, "километр", "километра", "километров"), true
	case "km->mi":
		return formatConverted(val/1.609344, "миля", "мили", "миль"), true
	case "ft->m":
		return formatConverted(val*0.3048, "метр", "метра", "метров"), true
	case "ft->cm":
		return formatConverted(val*30.48, "сантиметр", "сантиметра", "сантиметров"), true
	case "m->ft":
		return formatConverted(val/0.3048, "фут", "фута", "футов"), true
	case "mm->cm":
		return formatConverted(val/10.0, "сантиметр", "сантиметра", "сантиметров"), true
	case "cm->mm":
		return formatConverted(val*10.0, "миллиметр", "миллиметра", "миллиметров"), true
	case "mm->m":
		return formatConverted(val/1000.0, "метр", "метра", "метров"), true
	case "m->mm":
		return formatConverted(val*1000.0, "миллиметр", "миллиметра", "миллиметров"), true
	case "mm->in":
		return formatConverted(val/25.4, "дюйм", "дюйма", "дюймов"), true
	case "in->mm":
		return formatConverted(val*25.4, "миллиметр", "миллиметра", "миллиметров"), true
	case "in->cm":
		return formatConverted(val*2.54, "сантиметр", "сантиметра", "сантиметров"), true
	case "cm->in":
		return formatConverted(val/2.54, "дюйм", "дюйма", "дюймов"), true
	case "lb->kg":
		return formatConverted(val*0.45359237, "килограмм", "килограмма", "килограммов"), true
	case "kg->lb":
		return formatConverted(val/0.45359237, "фунт", "фунта", "фунтов"), true
	case "oz->g":
		return formatConverted(val*28.349523, "грамм", "грамма", "граммов"), true
	case "g->oz":
		return formatConverted(val/28.349523, "унция", "унции", "унций"), true
	}
	return "", false
}

func parseMathFloat(s string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(s, ",", "."), 64)
}

func formatMathResult(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "Слишком большое число для расчёта."
	}
	rounded := math.Round(v)
	if math.Abs(v-rounded) < 1e-9 && math.Abs(rounded) < 1e15 {
		n := int64(rounded)
		if n >= -99 && n <= 99 {
			w := cardinalRussian(int(n), false)
			return capitalizeFirst(w) + "."
		}
		return fmt.Sprintf("Будет %d.", n)
	}
	s := strconv.FormatFloat(v, 'f', 4, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	s = strings.ReplaceAll(s, ".", ",")
	return fmt.Sprintf("Будет %s.", s)
}

func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicodeUpper(r[0])
	return string(r)
}

func unicodeUpper(r rune) rune {
	if r >= 'а' && r <= 'я' {
		return r - ('а' - 'А')
	}
	if r == 'ё' {
		return 'Ё'
	}
	if r >= 'a' && r <= 'z' {
		return r - ('a' - 'A')
	}
	return r
}

// hasRussianAnaphora reports whether text contains Russian pronouns or
// discourse markers referring back to a prior conversational turn.
func hasRussianAnaphora(text string) bool {
	norm := dialogue.Normalize(text)
	if norm == "" {
		return false
	}
	for _, prefix := range []string{"а ", "но ", "и ", "еще ", "подробнее", "почему ", "зачем ", "как это", "что это"} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	fields := strings.Fields(norm)
	for _, w := range fields {
		switch w {
		case "он", "она", "оно", "они", "это", "этот", "эта", "эти", "этого", "этой", "этом",
			"его", "ее", "их", "ему", "ей", "им", "ним", "ней", "ними", "там", "туда", "оттуда",
			"еще", "подробнее", "дальше", "выше", "раньше", "предыдущий", "предыдущем":
			return true
		}
	}
	return false
}
