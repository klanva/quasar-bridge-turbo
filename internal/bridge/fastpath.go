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
	rePerRequestTTSMarkup = regexp.MustCompile("(?i)" + ttsMarkupRequestPattern)
	reNativeWhisperOnly   = regexp.MustCompile("(?i)" + ttsNativeWhisperPattern)
	ttsMarkupExclusions   = []string{
		"не голосом", "не шепотом", "не шёпотом", "не с эффектом", "не через мегафон",
		"скажи как ", "скажи, как ", "скажите как ", "скажите, как ",
		"расскажи как ", "расскажи, как ", "расскажите как ", "расскажите, как ",
		"сказать как ", "сказать, как ", "рассказать как ", "рассказать, как ",
	}

	reFastTimeQuery = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:(?:скажи|подскажи|назови)[,\s]+(?:(?:точное|текущее|сейчас)\s+)?время|(?:(?:скажи|подскажи|назови)[,\s]+)?(?:который\s+(?:сейчас\s+)?час|сколько\s+(?:сейчас\s+)?врем(?:ени|я)|какое\s+(?:сейчас\s+)?время|текущее\s+время|время\s+сейчас))(?:\s+(?:в\s+(?:москве|санкт[-\s]петербурге|питере|спб)|по\s+москве|сейчас))?[,\s!?.\p{P}]*$`)
	reFastDateQuery = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:скажи|подскажи|назови)?[,\s]*(?:какое\s+(?:сегодня\s+)?число|какая\s+(?:сегодня\s+)?дата|какой\s+(?:сегодня\s+)?день(?:\s+недели)?)[,\s!?.\p{P}]*$`)
	reFastGreeting  = regexp.MustCompile(`(?i)^(?:алиса[,\s!?.\p{P}]+)?(привет|приветик|здравствуй|здравствуйте|доброе\s+утро|добрый\s+день|добрый\s+вечер|хай|йоу|здорово|ты\s+тут|ты\s+здесь|ты\s+слышишь|проверка\s+связи|тест\s+связи|как\s+дела|как\s+ты)[,\s!?.\p{P}]*$`)
	reFastThanks    = regexp.MustCompile(`(?i)^(?:алиса[,\s!?.\p{P}]+)?(?:большое\s+спасибо|спасибо\s+большое|спасибо|благодарю|молодец|красава|отлично|супер|круто)[,\s!?.\p{P}]*$`)
	reFastStatus    = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:статус\s+(?:бриджа|моста|quasar[\s-]*bridge|квазар[\s-]*(?:бриджа|моста))|какая\s+(?:сейчас\s+)?модель(?:\s+(?:сейчас|используется|стоит|активна))?|сколько\s+работает\s+(?:бридж|мост)|время\s+работы\s+(?:бриджа|моста))[,\s!?.\p{P}]*$`)

	reFastMathPrefix = regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(?:сколько\s+будет|посчитай(?:те)?|вычисли(?:те)?|чему\s+рав(?:ен|но|на)|найди)\s+`)
	reFastSqrt       = regexp.MustCompile(`(?i)^(?:квадратный\s+)?корень\s+(?:из\s+)?(-?\d+(?:[.,]\d+)?)$`)
	reFastPercent    = regexp.MustCompile(`(?i)^(-?\d+(?:[.,]\d+)?)\s*(?:%|процент(?:а|ов)?)\s+от\s+(-?\d+(?:[.,]\d+)?)$`)
	reFastBinary     = regexp.MustCompile(`(?i)^(-?\d+(?:[.,]\d+)?)\s*(\+|-|−|\*|×|х|x|/|÷|плюс|минус|умножить\s+на|умнож(?:ь|ить)\s+на|на|разделить\s+на|поделить\s+на|делить\s+на)\s+(-?\d+(?:[.,]\d+)?)$`)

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

// ShouldUsePerRequestTTSMarkup reports whether text explicitly requests a voice,
// sound effect, or specific whisper delivery without being a plain Alice whisper
// command or a how-to/negated question.
func ShouldUsePerRequestTTSMarkup(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	if reNativeWhisperOnly.MatchString(text) {
		return false
	}
	lower := strings.ToLower(text)
	for _, ex := range ttsMarkupExclusions {
		if strings.Contains(lower, ex) {
			return false
		}
	}
	return rePerRequestTTSMarkup.MatchString(text)
}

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
	if reFastThanks.MatchString(trimmed) {
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "спасибо") || strings.Contains(lower, "благодарю") {
			return pickFastReply("thanks", fastRepliesThanks), true
		}
		return pickFastReply("praise", fastRepliesPraise), true
	}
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
	if reFastTimeQuery.MatchString(trimmed) {
		loc := loadLocationOrMoscow(timezone)
		t := now.In(loc)
		return formatTimeRussian(t), true
	}
	if reFastDateQuery.MatchString(trimmed) {
		loc := loadLocationOrMoscow(timezone)
		t := now.In(loc)
		return formatDateRussian(t), true
	}
	if ans, ok := tryFastMath(trimmed); ok {
		return ans, true
	}
	return "", false
}

func loadLocationOrMoscow(tz string) *time.Location {
	if strings.TrimSpace(tz) == "" {
		tz = "Europe/Moscow"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.FixedZone("MSK", 3*3600)
	}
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
	"триста": "300", "четыреста": "400", "пятьсот": "500", "тысяча": "1000", "тысячи": "1000",
}

func normalizeSpokenNumbers(s string) string {
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		w := strings.ToLower(fields[i])
		if val, ok := spokenNumberWords[w]; ok {
			n, _ := strconv.Atoi(val)
			// Combine simple two-word numbers like "двадцать пять" or "сто двадцать".
			if i+1 < len(fields) {
				if nextVal, ok2 := spokenNumberWords[strings.ToLower(fields[i+1])]; ok2 {
					n2, _ := strconv.Atoi(nextVal)
					if (n >= 20 && n < 100 && n%10 == 0 && n2 > 0 && n2 < 10) || (n >= 100 && n2 > 0 && n2 < 100) {
						n += n2
						i++
						if i+1 < len(fields) && n%10 == 0 && n%100 >= 20 {
							if nextVal3, ok3 := spokenNumberWords[strings.ToLower(fields[i+1])]; ok3 {
								n3, _ := strconv.Atoi(nextVal3)
								if n3 > 0 && n3 < 10 {
									n += n3
									i++
								}
							}
						}
					}
				}
			}
			out = append(out, strconv.Itoa(n))
			continue
		}
		out = append(out, fields[i])
	}
	return strings.Join(out, " ")
}

func tryFastMath(text string) (string, bool) {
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
