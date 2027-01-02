package bridge

import (
	"strings"
	"testing"
)

func TestSpeechText(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{
			name:  "reported ChatGPT source citation",
			input: "«Бавария» играет с «Кёльном» в пятницу, 20 ноября, в 22:30 по московскому времени. Матч пройдёт дома, в Мюнхене. ([app.fcbayern.com](https://app.fcbayern.com/en/?utm_source=openai)) .",
			want:  "«Бавария» играет с «Кёльном» в пятницу, 20 ноября, в 22:30 по московскому времени. Матч пройдёт дома, в Мюнхене.",
		},
		{
			name:  "punycode RF source citation",
			input: "Да, ты права: сегодня, второго января, день памяти праведного Иоанна Кронштадтского. Я ошиблась — его память действительно отмечают в этот день. ([xn--90aeea2bghkbmep4j.xn--p1ai](https://xn--90aeea2bghkbmep4j.xn--p1ai/narody-peterburga/index.php?ELEMENT_ID=4124&SECTION_ID=178&utm_source=openai))",
			want:  "Да, ты права: сегодня, второго января, день памяти праведного Иоанна Кронштадтского. Я ошиблась — его память действительно отмечают в этот день.",
		},
		{"punycode citation only", "([xn--90aeea2bghkbmep4j.xn--p1ai](https://xn--90aeea2bghkbmep4j.xn--p1ai/)).", ""},
		{"punycode multi-source badge", "Ответ готов. ([xn--90aeea2bghkbmep4j.xn--p1ai +2](https://xn--90aeea2bghkbmep4j.xn--p1ai/))", "Ответ готов."},
		{"multiple citations in parens", "Ответ готов. ([xn--90aeea2bghkbmep4j.xn--p1ai](https://xn--90aeea2bghkbmep4j.xn--p1ai/), [imonspb.ru](https://imonspb.ru/))", "Ответ готов."},
		{"bare punycode domain in parens", "Память отмечают сегодня. (xn--90aeea2bghkbmep4j.xn--p1ai)", "Память отмечают сегодня."},
		{"bare punycode domain inline", "По данным xn--90aeea2bghkbmep4j.xn--p1ai, сегодня праздник.", "По данным, сегодня праздник."},
		{"readable link label", "Смотри [расписание матчей](https://example.org/schedule).", "Смотри расписание матчей."},
		{"newline before source destination", "Ответ готов. ([example.org]\n(https://example.org)).", "Ответ готов."},
		{"whitespace before readable destination", "Смотри [расписание] \t\n (https://example.org).", "Смотри расписание."},
		{"meaningful source label", "[Источник света](https://example.org/lamp) — лампа.", "Источник света — лампа."},
		{"URL source label", "Ответ готов. ([https://example.org/a](https://example.org/a)).", "Ответ готов."},
		{"www source label", "Ответ готов. ([www.example.org](https://example.org)).", "Ответ готов."},
		{"bare URLs", "Ответ https://example.org/a и http://example.org/b готов.", "Ответ и готов."},
		{"www URL", "Смотри www.example.org/page, затем продолжай.", "Смотри, затем продолжай."},
		{"autolink", "Ответ готов. <https://example.org/a> Следующее предложение.", "Ответ готов. Следующее предложение."},
		{"URL sentence punctuation", "Смотри https://example.org/a. Следующее предложение!", "Смотри. Следующее предложение!"},
		{"URL query punctuation", "Смотри https://example.org/a?q=one&n=2, затем продолжай.", "Смотри, затем продолжай."},
		{"apostrophe in bare URL", "Смотри https://example.org/O'Brien. Дальше.", "Смотри. Дальше."},
		{"apostrophe in autolink", "Смотри <https://example.org/O'Brien>. Дальше.", "Смотри. Дальше."},
		{"balanced URL parentheses", "Ответ (https://example.org/wiki/Foo_(bar)). Дальше.", "Ответ. Дальше."},
		{"nested destination parentheses", "Смотри [статью](https://example.org/a(b(c))). Дальше.", "Смотри статью. Дальше."},
		{"useful outer parentheses", "Ответ ([подробнее](https://example.org)).", "Ответ (подробнее)."},
		{"URL only", "https://example.org/a", ""},
		{"citation only", "([example.org](https://example.org)).", ""},
		{"markup URL only", `<speaker voice="zahar"><speaker is_whisper="false">https://example.org`, `<speaker voice="zahar"><speaker is_whisper="false">`},
		{"markup and links", `<speaker voice="zahar"  speed="1.2">Зам+ок sil <[500]> и транскрипция <[t r a n s k rr ii p c y j schwa]>. ([example.org](https://example.org))`, `<speaker voice="zahar"  speed="1.2">Зам+ок sil <[500]> и транскрипция <[t r a n s k rr ii p c y j schwa]>.`},
		{"ordinary text unchanged", "  Зам+ок.\nНовый абзац C++ и 2+2.  ", "  Зам+ок.\nНовый абзац C++ и 2+2.  "},
		{"empty unchanged", "", ""},
		{"whitespace unchanged", " \n ", " \n "},
		{"sound markup unchanged", `<speaker audio="alice-sounds-game-win-1.opus">`, `<speaker audio="alice-sounds-game-win-1.opus">`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := speechText(tc.input); got != tc.want {
				t.Fatalf("speechText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSpeechTextBoundedMalformedBrackets(t *testing.T) {
	text := strings.Repeat("[", 100_000) + "https://example.org"
	if got := speechText(text); got != "" {
		t.Fatalf("malformed brackets leaked URL: %q", got)
	}
}

func TestSpeechTextDeepBracketsStillRemoveURLs(t *testing.T) {
	text := "До " + strings.Repeat("(", 20_000) + "https://example.org" + strings.Repeat(")", 20_000) + " после."
	if got := speechText(text); got != "До после." {
		t.Fatalf("deep brackets lost text or leaked URL: %q", got)
	}
}

func TestSpeechTextRussianSanitizer(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"bold and italic", "Это **важный** и *короткий* ответ.", "Это важный и короткий ответ."},
		{"inline and fenced code", "Запусти `go test` или:\n```bash\necho hi\n```", "Запусти go test или: echo hi"},
		{"headings quotes bullets", "### Итог\n> Цитата\n- Первый пункт\n• Второй пункт", "Итог Цитата Первый пункт Второй пункт"},
		{"citations and domain parens", "Курс вырос [1]【2†src】 (rbc.ru).", "Курс вырос."},
		{"emoji stripped", "Погода супер ☀️🔥👍!", "Погода супер!"},
		{"math symbols", "2 × 3 ≈ 6, 5 ≠ 4, x ≤ 10, y ≥ 1, шаг 1 → шаг 2", "2 умножить на 3 примерно 6, 5 не равно 4, x не больше 10, y не меньше 1, шаг 1 — шаг 2"},
		{"abbreviations expanded", "Яблоки, груши и т.д., т.е. фрукты и т.п. Скорость 60 км/ч или 10 м/с.", "Яблоки, груши и так далее, то есть фрукты и тому подобное. Скорость 60 километров в час или 10 метров в секунду."},
		{"units currencies and tech brands", "Цена $100 или 50 €, 16 ГБ и 100 Мбит/с по Wi-Fi на iPhone с AirPlay при 60 fps и 20°.", "Цена 100 долларов или 50 евро, 16 гигабайт и 100 мегабит в секунду по Вай-Фай на Айфон с ЭйрПлей при 60 кадров в секунду и 20 градусов."},
		{"preserves speaker markup with markdown", `<speaker voice="zahar">**Привет** 🔥! sil <[500]>`, `<speaker voice="zahar">Привет! sil <[500]>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := speechText(tc.input); got != tc.want {
				t.Fatalf("speechText(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
