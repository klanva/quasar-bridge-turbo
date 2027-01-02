package bridge

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

var (
	speechLinkRegexOnce     sync.Once
	speechMarkdownRegexOnce sync.Once
	speechUnitRegexOnce     sync.Once
	speechAbbrevRegexOnce   sync.Once
	speechTechRegexOnce     sync.Once

	speechSourceLabel *regexp.Regexp
	speechAudio       *regexp.Regexp

	reFencedCode         *regexp.Regexp
	reInlineCode         *regexp.Regexp
	reBoldDouble         *regexp.Regexp
	reStrike             *regexp.Regexp
	reItalicStar         *regexp.Regexp
	reHeading            *regexp.Regexp
	reBlockquote         *regexp.Regexp
	reBullet             *regexp.Regexp
	reHorizontalRule     *regexp.Regexp
	reCitationBracket    *regexp.Regexp
	reBareDomainParen    *regexp.Regexp
	reBarePunycodeDomain *regexp.Regexp
	reEmptyParens        *regexp.Regexp
	reTextOnlyLinkNotice *regexp.Regexp

	reMathMul   *regexp.Regexp
	reMathDiv   *regexp.Regexp
	reAbbrItd   *regexp.Regexp
	reAbbrTd    *regexp.Regexp
	reAbbrItp   *regexp.Regexp
	reAbbrTp    *regexp.Regexp
	reAbbrTe    *regexp.Regexp
	reAbbrTk    *regexp.Regexp
	reAbbrTo    *regexp.Regexp
	reAbbrDoNe  *regexp.Regexp
	reAbbrNe    *regexp.Regexp
	reAbbrKmh   *regexp.Regexp
	reAbbrMs    *regexp.Regexp

	reUnitRub       *regexp.Regexp
	reUnitUsdPrefix *regexp.Regexp
	reUnitUsdSuffix *regexp.Regexp
	reUnitEurPrefix *regexp.Regexp
	reUnitEurSuffix *regexp.Regexp
	reUnitDegC      *regexp.Regexp
	reUnitMah       *regexp.Regexp
	reUnitGhz       *regexp.Regexp
	reUnitMhz       *regexp.Regexp
	reUnitKhz       *regexp.Regexp
	reUnitHz        *regexp.Regexp
	reUnitTb        *regexp.Regexp
	reUnitGb        *regexp.Regexp
	reUnitMb        *regexp.Regexp
	reUnitKb        *regexp.Regexp
	reUnitGbps      *regexp.Regexp
	reUnitMbps      *regexp.Regexp
	reUnitKwh       *regexp.Regexp
	reUnitKw        *regexp.Regexp
	reUnitW         *regexp.Regexp
	reUnitDb        *regexp.Regexp
	reUnitFps       *regexp.Regexp

	reTechPronounce *regexp.Regexp

	speechMathReplacer = strings.NewReplacer(
		"→", " — ",
		"⇒", " — ",
		"←", " ",
		"↔", " ",
		"≈", "примерно ",
		"≠", " не равно ",
		"≤", " не больше ",
		"≥", " не меньше ",
		"•", " ",
	)
)

func initSpeechLinkRegexes() {
	speechLinkRegexOnce.Do(func() {
		speechSourceLabel = regexp.MustCompile(`(?i)^(?:(?:https?://|www\.)\S+|(?:[\p{L}\p{N}-]+\.)+(?:xn--[a-z0-9-]{2,59}|[\p{L}]{2,63})(?::[0-9]+)?(?:[/#?]\S*)?)(?:[ \t]+\+\d+)?$`)
		speechAudio = regexp.MustCompile(`(?i)<speaker\s+[^<>]*\baudio\s*=\s*(?:"[^"]+"|'[^']+')`)
	})
}

func initSpeechMarkdownRegexes() {
	speechMarkdownRegexOnce.Do(func() {
		reFencedCode = regexp.MustCompile("(?s)```[a-zA-Z0-9_+-]*[ \\t]*\\r?\\n?(.*?)```")
		reInlineCode = regexp.MustCompile("`([^`\\r\\n]+)`")
		reBoldDouble = regexp.MustCompile(`\*\*([^*\r\n]+?)\*\*|__([^_\r\n]+?)__`)
		reStrike = regexp.MustCompile(`~~([^~\r\n]+?)~~`)
		reItalicStar = regexp.MustCompile(`(^|[\s(\[«"'])\*([^*\s][^*\r\n]*?)\*([\s.,!?;:)\]»"']|$)`)
		reHeading = regexp.MustCompile(`(?m)^[ \t]*#{1,6}[ \t]+`)
		reBlockquote = regexp.MustCompile(`(?m)^[ \t]*>[ \t]+`)
		reBullet = regexp.MustCompile(`(?m)^[ \t]*(?:[-*•▪▫–—])[ \t]+`)
		reHorizontalRule = regexp.MustCompile(`(?m)^[ \t]*(?:---+|\*\*\*+|___+)[ \t]*$`)
		reCitationBracket = regexp.MustCompile(`【[^】]*】|\[\d{1,3}\]`)
		const bareDomainPattern = `(?:[\p{L}\p{N}-]+\.)+(?:xn--[a-z0-9-]{2,59}|ru|com|org|net|io|su|rf|рф|gov|edu|info|by|kz|ua|uk|de|fr|jp|cn|ai|dev|app|me|tv|news|pro|co|eu|site|online|store|shop|tech|xyz|media|wiki|moscow|москва|рус|сайт|онлайн|бел|укр|орг)(?::[0-9]+)?(?:[/#?][^\s,)]*)?(?:[ \t]+\+\d+)?`
		reBareDomainParen = regexp.MustCompile(`(?i)\(\s*` + bareDomainPattern + `(?:\s*,\s*` + bareDomainPattern + `)*\s*\)`)
		reBarePunycodeDomain = regexp.MustCompile(`(?i)(^|[\s(\[«"'])(?:(?:[\p{L}\p{N}-]+\.)*xn--[a-z0-9-]{2,59}(?:\.(?:xn--[a-z0-9-]{2,59}|[\p{L}]{2,63}))+(?::[0-9]+)?(?:[/#?][^\s)\]"»'.,;!?]*)?)`)
		reEmptyParens = regexp.MustCompile(`\(\s*\)`)
		reTextOnlyLinkNotice = regexp.MustCompile(`(?i)ссылка\s+доступна\s+в\s+текстовом\s+ответе[.!]?`)
	})
}

func initSpeechUnitRegexes() {
	speechUnitRegexOnce.Do(func() {
		reUnitRub = regexp.MustCompile(`(\d+)\s*₽`)
		reUnitUsdPrefix = regexp.MustCompile(`\$\s*(\d+)`)
		reUnitUsdSuffix = regexp.MustCompile(`(\d+)\s*\$`)
		reUnitEurPrefix = regexp.MustCompile(`€\s*(\d+)`)
		reUnitEurSuffix = regexp.MustCompile(`(\d+)\s*€`)
		reUnitDegC = regexp.MustCompile(`(\d+)\s*°(?:\s*[CС])?(?:\b|$|[\s.,!?;:)])`)
		reUnitMah = regexp.MustCompile(`(?i)(\d+)\s*мАч(?:\b|$|[\s.,!?;:)])`)
		reUnitGhz = regexp.MustCompile(`(?i)(\d+)\s*ГГц(?:\b|$|[\s.,!?;:)])`)
		reUnitMhz = regexp.MustCompile(`(?i)(\d+)\s*МГц(?:\b|$|[\s.,!?;:)])`)
		reUnitKhz = regexp.MustCompile(`(?i)(\d+)\s*кГц(?:\b|$|[\s.,!?;:)])`)
		reUnitHz = regexp.MustCompile(`(?i)(\d+)\s*Гц(?:\b|$|[\s.,!?;:)])`)
		reUnitTb = regexp.MustCompile(`(\d+)\s*(?:ТБ|Тб)(?:\b|$|[\s.,!?;:)])`)
		reUnitGb = regexp.MustCompile(`(\d+)\s*(?:ГБ|Гб)(?:\b|$|[\s.,!?;:)])`)
		reUnitMb = regexp.MustCompile(`(\d+)\s*(?:МБ|Мб)(?:\b|$|[\s.,!?;:)])`)
		reUnitKb = regexp.MustCompile(`(\d+)\s*(?:КБ|Кб)(?:\b|$|[\s.,!?;:)])`)
		reUnitGbps = regexp.MustCompile(`(?i)(\d+)\s*Гбит/с(?:\b|$|[\s.,!?;:)])`)
		reUnitMbps = regexp.MustCompile(`(?i)(\d+)\s*Мбит/с(?:\b|$|[\s.,!?;:)])`)
		reUnitKwh = regexp.MustCompile(`(?i)(\d+)\s*кВт[·*]ч(?:\b|$|[\s.,!?;:)])`)
		reUnitKw = regexp.MustCompile(`(?i)(\d+)\s*кВт(?:\b|$|[\s.,!?;:)])`)
		reUnitW = regexp.MustCompile(`(\d+)\s*Вт(?:\b|$|[\s.,!?;:)])`)
		reUnitDb = regexp.MustCompile(`(?i)(\d+)\s*дБ(?:\b|$|[\s.,!?;:)])`)
		reUnitFps = regexp.MustCompile(`(?i)(\d+)\s*fps(?:\b|$|[\s.,!?;:)])`)
	})
}

func initSpeechAbbrevRegexes() {
	speechAbbrevRegexOnce.Do(func() {
		reMathMul = regexp.MustCompile(`(\d)\s*×\s*(\d)`)
		reMathDiv = regexp.MustCompile(`(\d)\s*÷\s*(\d)`)
		reAbbrItd = regexp.MustCompile(`(?i)(^|[\s,(«"'])и\s+т\.\s*д\.`)
		reAbbrTd = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*д\.`)
		reAbbrItp = regexp.MustCompile(`(?i)(^|[\s,(«"'])и\s+т\.\s*п\.`)
		reAbbrTp = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*п\.`)
		reAbbrTe = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*е\.`)
		reAbbrTk = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*к\.`)
		reAbbrTo = regexp.MustCompile(`(?i)(^|[\s,(«"'])т\.\s*о\.`)
		reAbbrDoNe = regexp.MustCompile(`(?i)(^|[\s,(«"'\d])до\s+н\.\s*э\.`)
		reAbbrNe = regexp.MustCompile(`(?i)(^|[\s,(«"'\d])н\.\s*э\.`)
		reAbbrKmh = regexp.MustCompile(`(?i)(^|[\s\d])км/ч(?:\b|$|[\s.,!?;:)])`)
		reAbbrMs = regexp.MustCompile(`(?i)(^|[\s\d])м/с(?:\b|$|[\s.,!?;:)])`)
	})
}

func initSpeechTechRegex() {
	speechTechRegexOnce.Do(func() {
		reTechPronounce = regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(Wi-?Fi|Bluetooth|AirPlay|ChatGPT|OpenAI|GitHub|USB-C|USB|HDMI|VPN|API|YouTube|Telegram|Spotify|iPhone|iPad|MacBook|macOS|iOS|Android|Windows|Linux|Google|Apple|Python)($|[^\p{L}\p{N}_])`)
	})
}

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
			return strings.Join(getTTSMarkup().FindAllString(stripped, -1), "")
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
	// Single-pass UTF-8 byte classification avoids O(N*M) non-ASCII strings.ContainsAny
	// scans on plain Russian speech (ASCII < 0x80, Cyrillic = 0xD0/0xD1, °/×/÷ = 0xC2/0xC3,
	// emoji/bullets/arrows/₽/€/【 >= 0xE2).
	const (
		fAnglePlus uint32 = 1 << iota
		fBacktick
		fStar
		fUnder
		fTilde
		fHash
		fGT
		fDash
		fBracket
		fParen
		fDigit
		fASCIIAlpha
		fDot
		fSlash
		fDollar
		fC2C3
		fByte3Plus
	)
	var mask uint32
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c < 0x80 {
			switch {
			case c >= '0' && c <= '9':
				mask |= fDigit
			case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
				mask |= fASCIIAlpha
			case c == '<' || c == '+':
				mask |= fAnglePlus
			case c == '`':
				mask |= fBacktick
			case c == '*':
				mask |= fStar
			case c == '_':
				mask |= fUnder
			case c == '~':
				mask |= fTilde
			case c == '#':
				mask |= fHash
			case c == '>':
				mask |= fGT
			case c == '-':
				mask |= fDash
			case c == '[':
				mask |= fBracket
			case c == '(':
				mask |= fParen
			case c == '.':
				mask |= fDot
			case c == '/':
				mask |= fSlash
			case c == '$':
				mask |= fDollar
			}
		} else if c >= 0xE2 {
			mask |= fByte3Plus
		} else if c == 0xC2 || c == 0xC3 {
			mask |= fC2C3
		}
	}

	// Preserve <speaker ...>, sil <[500]>, and <[phonemes]> verbatim.
	var tags []string
	protected := text
	if mask&fAnglePlus != 0 {
		protected = getTTSMarkup().ReplaceAllStringFunc(text, func(m string) string {
			// Stress marks like "+о" should not be hidden as placeholders.
			if strings.HasPrefix(m, "+") {
				return m
			}
			idx := len(tags)
			tags = append(tags, m)
			return "\x00T" + string(rune('A'+idx%26)) + string(rune('0'+idx/26)) + "\x00"
		})
	}

	s := protected
	if mask&fBacktick != 0 {
		initSpeechMarkdownRegexes()
		if strings.Contains(s, "```") {
			s = reFencedCode.ReplaceAllString(s, " $1 ")
		}
		if strings.ContainsRune(s, '`') {
			s = reInlineCode.ReplaceAllString(s, "$1")
			s = strings.ReplaceAll(s, "`", "")
		}
	}
	if mask&(fStar|fUnder) != 0 && (strings.Contains(s, "**") || strings.Contains(s, "__")) {
		initSpeechMarkdownRegexes()
		s = reBoldDouble.ReplaceAllString(s, "$1$2")
	}
	if mask&fTilde != 0 && strings.Contains(s, "~~") {
		initSpeechMarkdownRegexes()
		s = reStrike.ReplaceAllString(s, "$1")
	}
	if mask&fStar != 0 && strings.ContainsRune(s, '*') {
		initSpeechMarkdownRegexes()
		s = reItalicStar.ReplaceAllString(s, "$1$2$3")
	}
	if mask&fHash != 0 {
		initSpeechMarkdownRegexes()
		s = reHeading.ReplaceAllString(s, "")
	}
	if mask&fGT != 0 {
		initSpeechMarkdownRegexes()
		s = reBlockquote.ReplaceAllString(s, "")
	}
	if mask&(fDash|fStar|fUnder) != 0 && (strings.Contains(s, "---") || strings.Contains(s, "***") || strings.Contains(s, "___")) {
		initSpeechMarkdownRegexes()
		s = reHorizontalRule.ReplaceAllString(s, "")
	}
	if mask&(fDash|fStar|fByte3Plus) != 0 {
		if mask&(fDash|fStar) != 0 || strings.ContainsAny(s, "•▪▫–—") {
			initSpeechMarkdownRegexes()
			s = reBullet.ReplaceAllString(s, "")
		}
	}

	if hasLinkNoticeCandidate(s) {
		initSpeechMarkdownRegexes()
		s = reTextOnlyLinkNotice.ReplaceAllString(s, " ")
	}
	if mask&(fBracket|fByte3Plus) != 0 && (mask&fBracket != 0 || strings.ContainsRune(s, '【')) {
		initSpeechMarkdownRegexes()
		s = reCitationBracket.ReplaceAllString(s, " ")
	}
	if mask&fParen != 0 {
		initSpeechMarkdownRegexes()
		s = reBareDomainParen.ReplaceAllString(s, " ")
		s = reEmptyParens.ReplaceAllString(s, " ")
	}
	if mask&(fASCIIAlpha|fDash|fDot) == fASCIIAlpha|fDash|fDot && hasPunycodeCandidate(s) {
		initSpeechMarkdownRegexes()
		s = reBarePunycodeDomain.ReplaceAllString(s, "${1} ")
		if mask&fParen != 0 {
			s = reEmptyParens.ReplaceAllString(s, " ")
		}
	}
	if mask&fDigit != 0 {
		if mask&fByte3Plus != 0 && strings.ContainsRune(s, '₽') {
			initSpeechUnitRegexes()
			s = reUnitRub.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitRub, "рубль", "рубля", "рублей")
			})
		}
		if mask&fDollar != 0 {
			initSpeechUnitRegexes()
			s = reUnitUsdPrefix.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitUsdPrefix, "доллар", "доллара", "долларов")
			})
			s = reUnitUsdSuffix.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnit(m, reUnitUsdSuffix, "доллар", "доллара", "долларов")
			})
		}
		if mask&fByte3Plus != 0 && strings.ContainsRune(s, '€') {
			initSpeechUnitRegexes()
			s = reUnitEurPrefix.ReplaceAllString(s, "$1 евро")
			s = reUnitEurSuffix.ReplaceAllString(s, "$1 евро")
		}
		if mask&fC2C3 != 0 && strings.ContainsRune(s, '°') {
			initSpeechUnitRegexes()
			s = reUnitDegC.ReplaceAllStringFunc(s, func(m string) string {
				return replacePluralUnitPreserveSuffix(m, reUnitDegC, "градус", "градуса", "градусов")
			})
		}
		if strings.ContainsAny(s, "ГМТКВгмтквдfF") {
			lower := strings.ToLower(s)
			if strings.Contains(lower, "мач") {
				initSpeechUnitRegexes()
				s = reUnitMah.ReplaceAllStringFunc(s, func(m string) string {
					return replaceUnitPreserve(m, "мач", "миллиампер часов")
				})
			}
			if strings.Contains(lower, "гц") {
				initSpeechUnitRegexes()
				s = reUnitGhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "ггц", "гигагерц") })
				s = reUnitMhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мгц", "мегагерц") })
				s = reUnitKhz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "кгц", "килогерц") })
				s = reUnitHz.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гц", "герц") })
			}
			if strings.Contains(lower, "бит/с") {
				initSpeechUnitRegexes()
				s = reUnitGbps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гбит/с", "гигабит в секунду") })
				s = reUnitMbps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мбит/с", "мегабит в секунду") })
			}
			if strings.Contains(s, "ТБ") || strings.Contains(s, "Тб") {
				initSpeechUnitRegexes()
				s = reUnitTb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "тб", "терабайт") })
			}
			if strings.Contains(s, "ГБ") || strings.Contains(s, "Гб") {
				initSpeechUnitRegexes()
				s = reUnitGb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "гб", "гигабайт") })
			}
			if strings.Contains(s, "МБ") || strings.Contains(s, "Мб") {
				initSpeechUnitRegexes()
				s = reUnitMb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "мб", "мегабайт") })
			}
			if strings.Contains(s, "КБ") || strings.Contains(s, "Кб") {
				initSpeechUnitRegexes()
				s = reUnitKb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "кб", "килобайт") })
			}
			if strings.Contains(lower, "вт") {
				initSpeechUnitRegexes()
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
				initSpeechUnitRegexes()
				s = reUnitDb.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "дб", "децибел") })
			}
			if strings.Contains(lower, "fps") {
				initSpeechUnitRegexes()
				s = reUnitFps.ReplaceAllStringFunc(s, func(m string) string { return replaceUnitPreserve(m, "fps", "кадров в секунду") })
			}
		}
	}
	if mask&fASCIIAlpha != 0 {
		s = replaceTechPronunciation(s)
	}

	if mask&(fC2C3|fByte3Plus) != 0 && strings.ContainsAny(s, "→←↔⇒≈≠≤≥×÷•") {
		if mask&fC2C3 != 0 && strings.ContainsRune(s, '×') {
			initSpeechAbbrevRegexes()
			s = reMathMul.ReplaceAllString(s, "$1 умножить на $2")
		}
		if mask&fC2C3 != 0 && strings.ContainsRune(s, '÷') {
			initSpeechAbbrevRegexes()
			s = reMathDiv.ReplaceAllString(s, "$1 разделить на $2")
		}
		s = speechMathReplacer.Replace(s)
	}

	if mask&fByte3Plus != 0 {
		if cleaned, removed := stripSpeechEmoji(s); removed {
			s = cleaned
		}
	}

	if mask&fDot != 0 {
		if strings.Contains(s, "т.") || strings.Contains(s, "Т.") {
			initSpeechAbbrevRegexes()
			s = replaceDotAbbrev(s, reAbbrItd, "и так далее")
			s = replaceDotAbbrev(s, reAbbrTd, "так далее")
			s = replaceDotAbbrev(s, reAbbrItp, "и тому подобное")
			s = replaceDotAbbrev(s, reAbbrTp, "тому подобное")
			s = reAbbrTe.ReplaceAllString(s, "${1}то есть")
			s = reAbbrTk.ReplaceAllString(s, "${1}так как")
			s = reAbbrTo.ReplaceAllString(s, "${1}таким образом")
		}
		if strings.Contains(s, "н.") || strings.Contains(s, "Н.") {
			initSpeechAbbrevRegexes()
			s = replaceDotAbbrev(s, reAbbrDoNe, "до нашей эры")
			s = replaceDotAbbrev(s, reAbbrNe, "нашей эры")
		}
	}
	if mask&fSlash != 0 {
		if strings.Contains(s, "/ч") || strings.Contains(s, "/Ч") {
			initSpeechAbbrevRegexes()
			s = reAbbrKmh.ReplaceAllStringFunc(s, func(m string) string {
				return replaceUnitPreserve(m, "км/ч", "километров в час")
			})
		}
		if strings.Contains(s, "/с") || strings.Contains(s, "/С") {
			initSpeechAbbrevRegexes()
			s = reAbbrMs.ReplaceAllStringFunc(s, func(m string) string {
				return replaceUnitPreserve(m, "м/с", "метров в секунду")
			})
		}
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

func hasASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// hasLinkNoticeCandidate is a zero-alloc pre-filter for "ссылка" (any case).
// UTF-8 Cyrillic 'с' = D1 81, 'С' = D0 A1, 'ы' = D1 8B, 'Ы' = D0 AB.
func hasLinkNoticeCandidate(s string) bool {
	for i := 0; i+5 < len(s); i++ {
		b0, b1 := s[i], s[i+1]
		if (b0 == 0xD1 && b1 == 0x81) || (b0 == 0xD0 && b1 == 0xA1) {
			b2, b3 := s[i+2], s[i+3]
			if (b2 == 0xD1 && b3 == 0x81) || (b2 == 0xD0 && b3 == 0xA1) {
				b4, b5 := s[i+4], s[i+5]
				if (b4 == 0xD1 && b5 == 0x8B) || (b4 == 0xD0 && b5 == 0xAB) {
					return true
				}
			}
		}
	}
	return false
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

func hasPunycodeCandidate(s string) bool {
	for i := 0; i+3 < len(s); i++ {
		if (s[i] == 'x' || s[i] == 'X') && (s[i+1] == 'n' || s[i+1] == 'N') && s[i+2] == '-' && s[i+3] == '-' {
			return true
		}
	}
	return false
}

func replaceTechPronunciation(s string) string {
	initSpeechTechRegex()
	// Loop up to 2 passes so adjacent matches separated by one space both transform.
	for range 2 {
		locs := reTechPronounce.FindAllStringSubmatchIndex(s, -1)
		if len(locs) == 0 {
			break
		}
		var out strings.Builder
		out.Grow(len(s) + len(locs)*8)
		last := 0
		changed := false
		for _, loc := range locs {
			out.WriteString(s[last:loc[0]])
			if spoken, ok := techPronunciationMap[strings.ToLower(s[loc[4]:loc[5]])]; ok {
				out.WriteString(s[loc[2]:loc[3]])
				out.WriteString(spoken)
				out.WriteString(s[loc[6]:loc[7]])
				changed = true
			} else {
				out.WriteString(s[loc[0]:loc[1]])
			}
			last = loc[1]
		}
		if !changed {
			break
		}
		out.WriteString(s[last:])
		s = out.String()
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
	// All emoji/variation-selector runes in isSpeechEmojiRune are >= U+200D
	// (UTF-8 leading byte >= 0xE2); pure ASCII + Cyrillic (0xD0/0xD1) skips rune decoding.
	has3Byte := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 0xE2 {
			has3Byte = true
			break
		}
	}
	if !has3Byte {
		return s, false
	}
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

func hasSpeechLinkCandidate(text string) bool {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '<', '[', '(':
			return true
		case ':':
			if i+2 < len(text) && text[i+1] == '/' && text[i+2] == '/' {
				return true
			}
		case 'w', 'W':
			if i+3 < len(text) && text[i+3] == '.' &&
				(text[i+1] == 'w' || text[i+1] == 'W') &&
				(text[i+2] == 'w' || text[i+2] == 'W') {
				return true
			}
		}
	}
	return false
}

func speechLinks(text string, depth int) (string, bool) {
	if !hasSpeechLinkCandidate(text) {
		return text, false
	}
	var out strings.Builder
	out.Grow(len(text))
	changed := false
	// Exhausted markup parsing falls through to flat URL removal. Bound both
	// nesting and failed delimiter scans, including malformed bracket runs.
	budget := 2 * len(text)
	for i := 0; i < len(text); {
		c := text[i]
		if c == '<' {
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
		if (c == 'h' || c == 'H' || c == 'w' || c == 'W') && speechURLPrefix(text[i:]) && speechURLBoundary(text, i) {
			out.WriteByte(' ')
			changed = true
			i = speechURLEnd(text, i)
			continue
		}
		if depth < 16 && budget > 0 && (c == '[' || c == '(') {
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
						initSpeechLinkRegexes()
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
						if strings.ContainsAny(inner, "<+") {
							out.WriteString(strings.Join(getTTSMarkup().FindAllString(inner, -1), ""))
						}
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
	plain := text
	if strings.ContainsAny(text, "<+") {
		initSpeechLinkRegexes()
		if speechAudio.MatchString(text) {
			return true
		}
		plain = getTTSMarkup().ReplaceAllString(text, "$1")
	}
	return strings.ContainsFunc(plain, func(r rune) bool {
		return !unicode.IsSpace(r) && !unicode.IsPunct(r) && !unicode.IsControl(r)
	})
}

func speechSpacing(text string) string {
	var out strings.Builder
	out.Grow(len(text))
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
