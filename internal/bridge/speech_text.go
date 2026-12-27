package bridge

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var speechSourceLabel = regexp.MustCompile(`(?i)^(?:(?:https?://|www\.)\S+|(?:[\p{L}\p{N}-]+\.)+[\p{L}]{2,63}(?::[0-9]+)?(?:[/#?]\S*)?)$`)
var speechAudio = regexp.MustCompile(`(?i)<speaker\s+[^<>]*\baudio\s*=\s*(?:"[^"]+"|'[^']+')`)

var (
	reFencedCode      = regexp.MustCompile("(?s)```[a-zA-Z0-9_+-]*[ \\t]*\\r?\\n?(.*?)```")
	reInlineCode      = regexp.MustCompile("`([^`\\r\\n]+)`")
	reBoldDouble      = regexp.MustCompile(`\*\*([^*\r\n]+?)\*\*|__([^_\r\n]+?)__`)
	reStrike          = regexp.MustCompile(`~~([^~\r\n]+?)~~`)
	reItalicStar      = regexp.MustCompile(`(^|[\s(\[«"'])\*([^*\s][^*\r\n]*?)\*([\s.,!?;:)\]»"']|$)`)
	reHeading         = regexp.MustCompile(`(?m)^[ \t]*#{1,6}[ \t]+`)
	reBlockquote      = regexp.MustCompile(`(?m)^[ \t]*>[ \t]+`)
	reBullet          = regexp.MustCompile(`(?m)^[ \t]*(?:[-*•▪▫–—])[ \t]+`)
	reHorizontalRule  = regexp.MustCompile(`(?m)^[ \t]*(?:---+|\*\*\*+|___+)[ \t]*$`)
	reCitationBracket = regexp.MustCompile(`【[^】]*】|\[\d{1,3}\]`)
	reBareDomainParen = regexp.MustCompile(`(?i)\(\s*(?:[\p{L}\p{N}-]+\.)+(?:ru|com|org|net|io|su|rf|рф|gov|edu|info|by|kz|ua|uk|de|fr|jp|cn|ai|dev|app|me|tv|news)\s*\)`)
	reMathMul         = regexp.MustCompile(`(\d)\s*×\s*(\d)`)
	reMathDiv         = regexp.MustCompile(`(\d)\s*÷\s*(\d)`)
	reAbbrItd         = regexp.MustCompile(`(?i)(^|[\s,(«"'])и\s+т\.\s*д\.`)
	reAbbrTd          = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*д\.`)
	reAbbrItp         = regexp.MustCompile(`(?i)(^|[\s,(«"'])и\s+т\.\s*п\.`)
	reAbbrTp          = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*п\.`)
	reAbbrTe          = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*е\.`)
	reAbbrKmh         = regexp.MustCompile(`(?i)(^|[\s\d])км/ч(?:\b|$|[\s.,!?;:)])`)
	reAbbrMs          = regexp.MustCompile(`(?i)(^|[\s\d])м/с(?:\b|$|[\s.,!?;:)])`)
	reEmptyParens     = regexp.MustCompile(`\(\s*\)`)
	reUnitRub            = regexp.MustCompile(`(\d+)\s*₽`)
	reUnitUsdPrefix      = regexp.MustCompile(`\$\s*(\d+)`)
	reUnitUsdSuffix      = regexp.MustCompile(`(\d+)\s*\$`)
	reUnitEurPrefix      = regexp.MustCompile(`€\s*(\d+)`)
	reUnitEurSuffix      = regexp.MustCompile(`(\d+)\s*€`)
	reUnitDegC           = regexp.MustCompile(`(\d+)\s*°(?:\s*[CС])?(?:\b|$|[\s.,!?;:)])`)
	reUnitMah            = regexp.MustCompile(`(?i)(\d+)\s*мАч(?:\b|$|[\s.,!?;:)])`)
	reUnitGhz            = regexp.MustCompile(`(?i)(\d+)\s*ГГц(?:\b|$|[\s.,!?;:)])`)
	reUnitMhz            = regexp.MustCompile(`(?i)(\d+)\s*МГц(?:\b|$|[\s.,!?;:)])`)
	reUnitKhz            = regexp.MustCompile(`(?i)(\d+)\s*кГц(?:\b|$|[\s.,!?;:)])`)
	reUnitHz             = regexp.MustCompile(`(?i)(\d+)\s*Гц(?:\b|$|[\s.,!?;:)])`)
	reUnitTb             = regexp.MustCompile(`(\d+)\s*(?:ТБ|Тб)(?:\b|$|[\s.,!?;:)])`)
	reUnitGb             = regexp.MustCompile(`(\d+)\s*(?:ГБ|Гб)(?:\b|$|[\s.,!?;:)])`)
	reUnitMb             = regexp.MustCompile(`(\d+)\s*(?:МБ|Мб)(?:\b|$|[\s.,!?;:)])`)
	reUnitKb             = regexp.MustCompile(`(\d+)\s*(?:КБ|Кб)(?:\b|$|[\s.,!?;:)])`)
	reUnitGbps           = regexp.MustCompile(`(?i)(\d+)\s*Гбит/с(?:\b|$|[\s.,!?;:)])`)
	reUnitMbps           = regexp.MustCompile(`(?i)(\d+)\s*Мбит/с(?:\b|$|[\s.,!?;:)])`)
	reUnitKwh            = regexp.MustCompile(`(?i)(\d+)\s*кВт[·*]ч(?:\b|$|[\s.,!?;:)])`)
	reUnitKw             = regexp.MustCompile(`(?i)(\d+)\s*кВт(?:\b|$|[\s.,!?;:)])`)
	reUnitW              = regexp.MustCompile(`(\d+)\s*Вт(?:\b|$|[\s.,!?;:)])`)
	reUnitDb             = regexp.MustCompile(`(?i)(\d+)\s*дБ(?:\b|$|[\s.,!?;:)])`)
	reUnitFps            = regexp.MustCompile(`(?i)(\d+)\s*fps(?:\b|$|[\s.,!?;:)])`)
	reAbbrTk             = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*к\.`)
	reAbbrTo             = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*о\.`)
	reAbbrDoNe           = regexp.MustCompile(`(?i)(^|[\s,(«"'\d])до\s+н\.\s*э\.`)
	reAbbrNe             = regexp.MustCompile(`(?i)(^|[\s,(«"'\d])н\.\s*э\.`)
	reTechPronounce      = regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(Wi-?Fi|Bluetooth|AirPlay|ChatGPT|OpenAI|GitHub|USB-C|USB|HDMI|VPN|API|YouTube|Telegram|Spotify|iPhone|iPad|MacBook|macOS|iOS|Android|Windows|Linux|Google|Apple|Python)($|[^\p{L}\p{N}_])`)
	reTextOnlyLinkNotice = regexp.MustCompile(`(?i)ссылка\s+доступна\s+в\s+текстовом\s+ответе[.!]?`)
)

// speechText leaves the displayed answer and dialogue history to the caller.
func speechText(text string) string {
	stripped, changed := speechLinks(text, 0)
	sanitized, mdChanged := sanitizeRussianSpeech(stripped)
	if !changed && !mdChanged {
		return text
	}
	stripped = speechSpacing(sanitized)
	if !speechReadable(stripped) {
		if changed {
			return strings.Join(ttsMarkup.FindAllString(stripped, -1), "")
		}
		return stripped
	}
	return stripped
}

// sanitizeRussianSpeech strips Markdown, citations, emoji, and math symbols,
// and expands common Russian abbreviations while keeping TTS markup opaque.
func sanitizeRussianSpeech(text string) (string, bool) {
	if text == "" {
		return text, false
	}
	// Preserve <speaker ...>, sil <[500]>, and <[phonemes]> verbatim.
	var tags []string
	protected := ttsMarkup.ReplaceAllStringFunc(text, func(m string) string {
		// Stress marks like "+о" should not be hidden as placeholders.
		if strings.HasPrefix(m, "+") {
			return m
		}
		idx := len(tags)
		tags = append(tags, m)
		return "\x00T" + string(rune('A'+idx%26)) + string(rune('0'+idx/26)) + "\x00"
	})

	s := protected
	if strings.Contains(s, "```") {
		s = reFencedCode.ReplaceAllString(s, " $1 ")
	}
	if strings.ContainsRune(s, '`') {
		s = reInlineCode.ReplaceAllString(s, "$1")
		s = strings.ReplaceAll(s, "`", "")
	}
	if strings.Contains(s, "**") || strings.Contains(s, "__") {
		s = reBoldDouble.ReplaceAllString(s, "$1$2")
	}
	if strings.Contains(s, "~~") {
		s = reStrike.ReplaceAllString(s, "$1")
	}
	if strings.ContainsRune(s, '*') {
		s = reItalicStar.ReplaceAllString(s, "$1$2$3")
	}
	if strings.ContainsRune(s, '#') {
		s = reHeading.ReplaceAllString(s, "")
	}
	if strings.ContainsRune(s, '>') {
		s = reBlockquote.ReplaceAllString(s, "")
	}
	s = reHorizontalRule.ReplaceAllString(s, "")
	s = reBullet.ReplaceAllString(s, "")

	if strings.Contains(strings.ToLower(s), "ссылка") {
		s = reTextOnlyLinkNotice.ReplaceAllString(s, " ")
	}
	if strings.ContainsAny(s, "[【") {
		s = reCitationBracket.ReplaceAllString(s, " ")
	}
	if strings.ContainsRune(s, '(') {
		s = reBareDomainParen.ReplaceAllString(s, " ")
		s = reEmptyParens.ReplaceAllString(s, " ")
	}
	if strings.ContainsAny(s, "₽°$€") || strings.ContainsAny(s, "ГМТКВгмтквдfF") {
		if strings.ContainsRune(s, '₽') {
			s = reUnitRub.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitRub, "рубль", "рубля", "рублей")
			})
		}
		if strings.ContainsRune(s, '$') {
			s = reUnitUsdPrefix.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitUsdPrefix, "доллар", "доллара", "долларов")
			})
			s = reUnitUsdSuffix.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitUsdSuffix, "доллар", "доллара", "долларов")
			})
		}
		if strings.ContainsRune(s, '€') {
			s = reUnitEurPrefix.ReplaceAllString(s, "$1 евро")
			s = reUnitEurSuffix.ReplaceAllString(s, "$1 евро")
		}
		if strings.ContainsRune(s, '°') {
			s = reUnitDegC.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnitPreserveSuffix(m, reUnitDegC, "градус", "градуса", "градусов")
			})
		}
		lower := strings.ToLower(s)
		if strings.Contains(lower, "мач") {
			s = reUnitMah.ReplaceAllStringFunc(s, func(m string) string {
				return replaceUnitPreserve(m, "мач", "миллиампер часов")
			})
		}
		if strings.Contains(lower, "гц") {
			s = reUnitGhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "ггц", "гигагерц") })
			s = reUnitMhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мгц", "мегагерц") })
			s = reUnitKhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "кгц", "килогерц") })
			s = reUnitHz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гц", "герц") })
		}
		if strings.Contains(lower, "бит/с") {
			s = reUnitGbps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гбит/с", "гигабит в секунду") })
			s = reUnitMbps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мбит/с", "мегабит в секунду") })
		}
		if strings.Contains(s, "ТБ") || strings.Contains(s, "Тб") {
			s = reUnitTb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "тб", "терабайт") })
		}
		if strings.Contains(s, "ГБ") || strings.Contains(s, "Гб") {
			s = reUnitGb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гб", "гигабайт") })
		}
		if strings.Contains(s, "МБ") || strings.Contains(s, "Мб") {
			s = reUnitMb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мб", "мегабайт") })
		}
		if strings.Contains(s, "КБ") || strings.Contains(s, "Кб") {
			s = reUnitKb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "кб", "килобайт") })
		}
		if strings.Contains(lower, "вт") {
			s = reUnitKwh.ReplaceAllStringFunc(s, func(m string) string {
				if strings.ContainsRune(m, '·') {
					return replaceUnitPreserve(m, "квт·ч", "киловатт-часов")
				}
				return replaceUnitPreserve(m, "квт*ч", "киловатт-часов")
			})
			s = reUnitKw.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "квт", "киловатт") })
			s = reUnitW.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "вт", "ватт") })
		}
		if strings.Contains(lower, "дб") {
			s = reUnitDb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "дб", "децибел") })
		}
		if strings.Contains(lower, "fps") {
			s = reUnitFps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "fps", "кадров в секунду") })
		}
	}
	if hasASCIIAlpha(s) {
		s = replaceTechPronunciation(s)
	}

	if strings.ContainsAny(s, "→←↔⇒≈≠≤≥×÷•") {
		s = reMathMul.ReplaceAllString(s, "$1 умножить на $2")
		s = reMathDiv.ReplaceAllString(s, "$1 разделить на $2")
		s = strings.NewReplacer(
			"→", " — ",
			"⇒", " — ",
			"←", " ",
			"↔", " ",
			"≈", "примерно ",
			"≠", " не равно ",
			"≤", " не больше ",
			"≥", " не меньше ",
			"•", " ",
		).Replace(s)
	}

	if cleaned, removed := stripSpeechEmoji(s); removed {
		s = cleaned
	}

	if strings.ContainsAny(s, "./") {
		s = replaceDotAbbrev(s, reAbbrItd, "и так далее")
		s = replaceDotAbbrev(s, reAbbrTd, "так далее")
		s = replaceDotAbbrev(s, reAbbrItp, "и тому подобное")
		s = replaceDotAbbrev(s, reAbbrTp, "тому подобное")
		s = reAbbrTe.ReplaceAllString(s, "${1}то есть")
		s = reAbbrTk.ReplaceAllString(s, "${1}так как")
		s = reAbbrTo.ReplaceAllString(s, "${1}таким образом")
		s = replaceDotAbbrev(s, reAbbrDoNe, "до нашей эры")
		s = replaceDotAbbrev(s, reAbbrNe, "нашей эры")
		s = reAbbrKmh.ReplaceAllStringFunc(s, func(m string) string {
			return replaceUnitPreserve(m, "км/ч", "километров в час")
		})
		s = reAbbrMs.ReplaceAllStringFunc(s, func(m string) string {
			return replaceUnitPreserve(m, "м/с", "метров в секунду")
		})
	}

	if s == protected {
		return text, false
	}
	for i, tag := range tags {
		placeholder := "\x00T" + string(rune('A'+i%26)) + string(rune('0'+i/26)) + "\x00"
		s = strings.ReplaceAll(s, placeholder, tag)
	}
	return s, s != text
}

func replaceDotAbbrev(s string, re *regexp.Regexp, replacement string) string {
	locs := re.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s) + len(locs)*16)
	last := 0
	for _, loc := range locs {
		out.WriteString(s[last:loc[0]])
		if loc[2] >= 0 && loc[3] > loc[2] {
			out.WriteString(s[loc[2]:loc[3]])
		}
		out.WriteString(replacement)
		// Preserve sentence-ending period when followed by end-of-string or a new capitalized sentence.
		rest := strings.TrimLeftFunc(s[loc[1]:], unicode.IsSpace)
		if rest == "" {
			out.WriteByte('.')
		} else if r, _ := utf8.DecodeRuneInString(rest); unicode.IsUpper(r) {
			out.WriteByte('.')
		}
		last = loc[1]
	}
	out.WriteString(s[last:])
	return out.String()
}

func replacePluralUnit(match string, re *regexp.Regexp, one, few, many string) string {
	sub := re.FindStringSubmatch(match)
	if len(sub) < 2 {
		return match
	}
	n, err := strconv.Atoi(sub[1])
	if err != nil {
		return sub[1] + " " + many
	}
	return sub[1] + " " + pluralRussian(n, one, few, many)
}

func replacePluralUnitPreserveSuffix(match string, re *regexp.Regexp, one, few, many string) string {
	sub := re.FindStringSubmatch(match)
	if len(sub) < 2 {
		return match
	}
	suffix := ""
	if r, size := utf8.DecodeLastRuneInString(match); size > 0 && (unicode.IsSpace(r) || strings.ContainsRune(".,!?;:)", r)) {
		suffix = match[len(match)-size:]
	}
	n, err := strconv.Atoi(sub[1])
	if err != nil {
		return sub[1] + " " + many + suffix
	}
	return sub[1] + " " + pluralRussian(n, one, few, many) + suffix
}

var techPronunciationMap = map[string]string{
	"wi-fi":     "Вай-Фай",
	"wifi":      "Вай-Фай",
	"bluetooth": "Блютуз",
	"airplay":   "ЭйрПлей",
	"chatgpt":   "Чат Джи-Пи-Ти",
	"openai":    "Опен Эй-Ай",
	"github":    "Гитхаб",
	"usb-c":     "Ю-Эс-Би Си",
	"usb":       "Ю-Эс-Би",
	"hdmi":      "Эйч-Ди-Эм-Ай",
	"vpn":       "Ви-Пи-Эн",
	"api":       "Эй-Пи-Ай",
	"youtube":   "Ютуб",
	"telegram":  "Телеграм",
	"spotify":   "Спотифай",
	"iphone":    "Айфон",
	"ipad":      "Айпад",
	"macbook":   "Макбук",
	"macos":     "мак-о-эс",
	"ios":       "ай-о-эс",
	"android":   "Андроид",
	"windows":   "Виндовс",
	"linux":     "Линукс",
	"google":    "Гугл",
	"apple":     "Эппл",
	"python":    "Пайтон",
}

func hasASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return true
		}
	}
	return false
}

func replaceTechPronunciation(s string) string {
	// Loop up to 2 passes so adjacent matches separated by one space both transform.
	for range 2 {
		next := reTechPronounce.ReplaceAllStringFunc(s, func(m string) string {
			sub := reTechPronounce.FindStringSubmatch(m)
			if len(sub) < 4 {
				return m
			}
			if spoken, ok := techPronunciationMap[strings.ToLower(sub[2])]; ok {
				return sub[1] + spoken + sub[3]
			}
			return m
		})
		if next == s {
			break
		}
		s = next
	}
	return s
}

func replaceUnitPreserve(match, unit, spoken string) string {
	lower := strings.ToLower(match)
	idx := strings.Index(lower, unit)
	if idx < 0 {
		return match
	}
	prefix := match[:idx]
	suffix := match[idx+len(unit):]
	if prefix != "" {
		last, _ := utf8.DecodeLastRuneInString(prefix)
		if unicode.IsDigit(last) {
			prefix += " "
		}
	}
	return prefix + spoken + suffix
}

func stripSpeechEmoji(s string) (string, bool) {
	found := false
	for _, r := range s {
		if isSpeechEmojiRune(r) {
			found = true
			break
		}
	}
	if !found {
		return s, false
	}
	var out strings.Builder
	out.Grow(len(s))
	for _, r := range s {
		if isSpeechEmojiRune(r) {
			continue
		}
		out.WriteRune(r)
	}
	return out.String(), true
}

func isSpeechEmojiRune(r rune) bool {
	switch {
	case r == '\uFE0F' || r == '\uFE0E' || r == '\u200D' || r == '\u20E3':
		return true
	case r >= 0x1F300 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0x2300 && r <= 0x23FF:
		return true
	case r >= 0x1F1E6 && r <= 0x1F1FF:
		return true
	default:
		return false
	}
}

func speechLinks(text string, depth int) (string, bool) {
	var out strings.Builder
	changed := false
	// Exhausted markup parsing falls through to flat URL removal. Bound both
	// nesting and failed delimiter scans, including malformed bracket runs.
	budget := 2 * len(text)
	for i := 0; i < len(text); {
		if text[i] == '<' {
			if end := speechAngleEnd(text, i, &budget); end > i {
				inside := text[i+1 : end-1]
				if speechURLPrefix(inside) && !strings.ContainsFunc(inside, unicode.IsSpace) {
					out.WriteByte(' ')
					changed = true
				} else {
					// Speaker attributes, pauses and phonemes are opaque to URL removal.
					out.WriteString(text[i:end])
				}
				i = end
				continue
			}
		}
		if speechURLPrefix(text[i:]) && speechURLBoundary(text, i) {
			out.WriteByte(' ')
			changed = true
			i = speechURLEnd(text, i)
			continue
		}
		if depth < 16 && budget > 0 && (text[i] == '[' || text[i] == '(') {
			open, close := text[i], byte(')')
			if open == '[' {
				close = ']'
			}
			if end := speechPairEnd(text, i, open, close, &budget); end > i {
				destinationStart := end + 1
				for destinationStart < len(text) {
					r, size := utf8.DecodeRuneInString(text[destinationStart:])
					if !unicode.IsSpace(r) {
						break
					}
					destinationStart += size
				}
				if open == '[' && destinationStart < len(text) && text[destinationStart] == '(' {
					if destination := speechPairEnd(text, destinationStart, '(', ')', &budget); destination > end {
						label := text[i+1 : end]
						if speechSourceLabel.MatchString(strings.TrimSpace(label)) {
							out.WriteByte(' ')
						} else {
							label, _ = speechLinks(label, depth+1)
							out.WriteString(label)
						}
						changed, i = true, destination+1
						continue
					}
				}
				inner, removed := speechLinks(text[i+1:end], depth+1)
				if removed {
					changed = true
					if speechReadable(inner) {
						out.WriteByte(open)
						out.WriteString(inner)
						out.WriteByte(close)
					} else {
						out.WriteString(strings.Join(ttsMarkup.FindAllString(inner, -1), ""))
						out.WriteByte(' ')
					}
				} else {
					out.WriteString(text[i : end+1])
				}
				i = end + 1
				continue
			}
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String(), changed
}

func speechURLPrefix(text string) bool {
	return len(text) >= 8 && strings.EqualFold(text[:8], "https://") ||
		len(text) >= 7 && strings.EqualFold(text[:7], "http://") ||
		len(text) >= 4 && strings.EqualFold(text[:4], "www.")
}

func speechURLBoundary(text string, at int) bool {
	if at == 0 {
		return true
	}
	previous, _ := utf8.DecodeLastRuneInString(text[:at])
	return !unicode.IsLetter(previous) && !unicode.IsDigit(previous) && previous != '_' && previous != '@'
}

func speechURLEnd(text string, start int) int {
	depth, end := 0, start
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if unicode.IsSpace(r) || strings.ContainsRune("<>[]\"«»", r) || r == ')' && depth == 0 {
			break
		}
		if r == '(' {
			depth++
		} else if r == ')' {
			depth--
		}
		end += size
	}
	return start + len(strings.TrimRight(text[start:end], ".,;:!?"))
}

func speechPairEnd(text string, start int, open, close byte, budget *int) int {
	depth := 0
	for i := start; i < len(text); i++ {
		if *budget <= 0 {
			return -1
		}
		*budget--
		if text[i] == '\\' {
			i++
			continue
		}
		if text[i] == open {
			depth++
		} else if text[i] == close {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func speechAngleEnd(text string, start int, budget *int) int {
	quote := byte(0)
	autolink := speechURLPrefix(text[start+1:])
	for i := start + 1; i < len(text); i++ {
		if *budget <= 0 {
			return -1
		}
		*budget--
		if quote != 0 {
			if text[i] == quote {
				quote = 0
			}
		} else if !autolink && (text[i] == '\'' || text[i] == '"') {
			quote = text[i]
		} else if text[i] == '>' {
			return i + 1
		} else if text[i] == '\n' {
			break
		}
	}
	return -1
}

func speechReadable(text string) bool {
	if speechAudio.MatchString(text) {
		return true
	}
	plain := ttsMarkup.ReplaceAllString(text, "$1")
	return strings.ContainsFunc(plain, func(r rune) bool {
		return !unicode.IsSpace(r) && !unicode.IsPunct(r) && !unicode.IsControl(r)
	})
}

func speechSpacing(text string) string {
	var out strings.Builder
	var previous rune
	space := false
	budget := 2 * len(text)
	for i := 0; i < len(text); {
		if text[i] == '<' {
			if end := speechAngleEnd(text, i, &budget); end > i {
				if space && out.Len() > 0 {
					out.WriteByte(' ')
				}
				out.WriteString(text[i:end])
				i, previous, space = end, '>', false
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && previous == r && strings.ContainsRune(".!?;,", r) {
			space = false
			continue
		}
		if space && out.Len() > 0 && !strings.ContainsRune(",.;:!?)]}", r) && !strings.ContainsRune("([{", previous) {
			out.WriteByte(' ')
		}
		out.WriteRune(r)
		previous, space = r, false
	}
	return out.String()
}
