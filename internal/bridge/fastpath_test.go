package bridge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func TestTryFastPathTimeAndDate(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	now := time.Date(2026, time.December, 27, 12, 15, 0, 0, msk)

	for _, q := range []string{
		"Который час?",
		"Алиса, сколько сейчас времени",
		"Сколько время",
		"Подскажи время в Питере",
		"Текущее время в Москве",
	} {
		got, ok := tryFastPathAt(q, "Europe/Moscow", now, nil)
		if !ok || got != "Сейчас двенадцать часов пятнадцать минут." {
			t.Errorf("%q => (%q, %v)", q, got, ok)
		}
	}

	exactHour := time.Date(2026, time.December, 27, 8, 0, 0, 0, msk)
	if got, ok := tryFastPathAt("который час", "Europe/Moscow", exactHour, nil); !ok || got != "Сейчас ровно восемь часов." {
		t.Fatalf("exact hour => (%q, %v)", got, ok)
	}

	femMin := time.Date(2026, time.December, 27, 21, 1, 0, 0, msk)
	if got, ok := tryFastPathAt("сколько времени", "Europe/Moscow", femMin, nil); !ok || got != "Сейчас двадцать один час одна минута." {
		t.Fatalf("feminine minute => (%q, %v)", got, ok)
	}

	// Non-local cities or cooking questions must NOT match fastpath.
	for _, q := range []string{
		"Сколько времени в Токио?",
		"Сколько времени варить яйца?",
	} {
		if got, ok := tryFastPathAt(q, "Europe/Moscow", now, nil); ok {
			t.Errorf("false positive time fastpath on %q => %q", q, got)
		}
	}

	for _, q := range []string{"Какое сегодня число?", "Какой день недели", "Какая сегодня дата"} {
		got, ok := tryFastPathAt(q, "Europe/Moscow", now, nil)
		if !ok || got != "Сегодня воскресенье, двадцать седьмое декабря." {
			t.Errorf("%q => (%q, %v)", q, got, ok)
		}
	}
}

func TestTryFastPathMath(t *testing.T) {
	for _, tc := range []struct{ q, want string }{
		{"Сколько будет 15 умножить на 24?", "Будет 360."},
		{"посчитай два плюс два", "Четыре."},
		{"100 разделить на 4", "Двадцать пять."},
		{"15 процентов от 200", "Тридцать."},
		{"корень из 144", "Двенадцать."},
		{"квадратный корень из 81", "Девять."},
		{"10 / 0", "На ноль делить нельзя."},
		{"25 + 17", "Сорок два."},
		{"сколько будет 7 разделить на 2", "Будет 3,5."},
		{"пятнадцать умножить на три", "Сорок пять."},
	} {
		got, ok := tryFastPathAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || got != tc.want {
			t.Errorf("%q => (%q, %v), want %q", tc.q, got, ok, tc.want)
		}
	}
	if got, ok := tryFastPathAt("5 на 5", "Europe/Moscow", time.Now(), nil); ok {
		t.Fatalf("unexpected match on bare '5 на 5': %q", got)
	}
}

func TestTryFastPathStatus(t *testing.T) {
	statusFn := func() (string, time.Duration) {
		return "gpt-6-luna", 2*time.Hour + 15*time.Minute
	}
	for _, q := range []string{"статус бриджа", "какая модель сейчас", "сколько работает бридж"} {
		got, ok := tryFastPathAt(q, "Europe/Moscow", time.Now(), statusFn)
		if !ok || !strings.Contains(got, "gpt-6-luna") || !strings.Contains(got, "2 часа 15 минут") {
			t.Errorf("%q => (%q, %v)", q, got, ok)
		}
	}
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func TestTryFastPathGreeting(t *testing.T) {
	for _, tc := range []struct {
		q    string
		pool []string
	}{
		{"Привет", fastRepliesHello},
		{"Алиса, привет!", fastRepliesHello},
		{"Приветик", fastRepliesHello},
		{"Хай", fastRepliesHello},
		{"Здравствуй", fastRepliesHelloFormal},
		{"Здравствуйте!", fastRepliesHelloFormal},
		{"Доброе утро", fastRepliesMorning},
		{"Добрый день", fastRepliesDay},
		{"Добрый вечер", fastRepliesEvening},
		{"Ты тут?", fastRepliesCheck},
		{"Алиса, ты здесь?", fastRepliesCheck},
		{"Проверка связи", fastRepliesCheck},
		{"Как дела?", fastRepliesHowAreYou},
		{"Спасибо", fastRepliesThanks},
		{"Благодарю", fastRepliesThanks},
		{"Молодец", fastRepliesPraise},
	} {
		got, ok := tryFastPathAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || !containsString(tc.pool, got) {
			t.Errorf("%q => (%q, %v), want one of %v", tc.q, got, ok, tc.pool)
		}
	}

	// Verify "Спасибо" never replies with plain "Пожалуйста!" and varies without repeating back-to-back.
	seen := map[string]bool{}
	prev := ""
	for i := 0; i < 20; i++ {
		got, ok := tryFastPathAt("Спасибо", "Europe/Moscow", time.Now(), nil)
		if !ok || strings.Contains(strings.ToLower(got), "пожалуйста") {
			t.Fatalf("unexpected thanks reply: %q (ok=%v)", got, ok)
		}
		if got == prev {
			t.Fatalf("thanks reply repeated back-to-back: %q", got)
		}
		seen[got] = true
		prev = got
	}
	if len(seen) < 3 {
		t.Fatalf("thanks replies lack variety: %v", seen)
	}

	for _, q := range []string{
		"Привет, расскажи про космос",
		"Добрый день, какая сегодня погода?",
		"Ты тут вообще понимаешь, что происходит?",
	} {
		if got, ok := tryFastPathAt(q, "Europe/Moscow", time.Now(), nil); ok {
			t.Errorf("non-standalone greeting matched fastpath: %q => %q", q, got)
		}
	}
}

func TestShouldUsePerRequestTTSMarkup(t *testing.T) {
	for _, q := range []string{
		"Ответь голосом Захара, сколько планет в системе",
		"Скажи через мегафон привет",
		"Объяви шёпотом отправление поезда",
		"Добавь звук мяуканья в ответ",
	} {
		if !ShouldUsePerRequestTTSMarkup(q) {
			t.Errorf("expected per-request TTS markup for %q", q)
		}
	}
	for _, q := range []string{
		"Скажи шёпотом",
		"Говори шепотом",
		"Почему небо голубое?",
		"Не отвечай голосом Захара",
		"Расскажи как произнести с эффектом мегафона",
	} {
		if ShouldUsePerRequestTTSMarkup(q) {
			t.Errorf("unexpected per-request TTS markup for %q", q)
		}
	}
}

func TestStandaloneRefusalsAndRetryResetExpansion(t *testing.T) {
	for _, text := range []string{
		"Не могу найти информацию об этом.",
		"К сожалению, не получилось найти ответ.",
		"Извините, ничего не нашлось.",
		"Давайте сменим тему.",
		"Сменим тему, пожалуйста.",
		"Ой, я запуталась.",
		"Я ещё только учусь.",
		"Не хочу об этом говорить.",
		"Не в курсе, если честно.",
	} {
		if !IsRefusal(text) {
			t.Errorf("expected refusal for %q", text)
		}
	}
	if IsRefusal("Автор написал: я не могу найти выход. Разберём цитату.") {
		t.Fatal("quoted refusal mid-sentence triggered IsRefusal")
	}

	for _, cmd := range []string{"спроси у нейросети", "подумай лучше", "ответь ты", "переделай ответ"} {
		if !isRetryCommand(cmd) {
			t.Errorf("expected retry command for %q", cmd)
		}
	}
	for _, cmd := range []string{"новая тема", "сбрось диалог"} {
		if !dialogue.IsReset(cmd) {
			t.Errorf("expected dialogue reset for %q", cmd)
		}
	}
}

func TestEnginePerRequestTTSMarkupAndFastPath(t *testing.T) {
	llmCalled := false
	e := &Engine{
		Timezone:            "Europe/Moscow",
		PerRequestTTSMarkup: true,
		FastPathStatus:      func() (string, time.Duration) { return "gpt-6-luna", time.Hour },
		LLM: completionFunc(func(_ context.Context, m []llm.Message, _ bool) (string, error) {
			llmCalled = true
			if !strings.Contains(m[0].Content, "<speaker voice=") {
				t.Errorf("per-request TTS markup prompt missing: %q", m[0].Content)
			}
			if !strings.Contains(m[0].Content, "Сегодня:") {
				t.Errorf("date stamp missing from system prompt: %q", m[0].Content)
			}
			return `<speaker voice="zahar">Привет!`, nil
		}),
	}
	cfg := DefaultRoutingConfig()
	cfg.DefaultRoute = "llm"
	cfg.Rules = nil
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}

	// Fastpath skips LLM completely.
	if d := e.PreviewRoute(t.Context(), "сколько будет 12 плюс 8"); d.Route != "fastpath" {
		t.Fatalf("PreviewRoute fastpath = %+v", d)
	}
	res, err := e.Resolve(t.Context(), "сколько будет 12 плюс 8")
	if err != nil || res.Answer != "Двадцать." || llmCalled {
		t.Fatalf("fastpath failed: res=%+v err=%v llmCalled=%v", res, err, llmCalled)
	}

	// Per-request TTS markup hits LLM and preserves speech markup.
	res, err = e.Resolve(t.Context(), "Ответь голосом Захара привет")
	if err != nil || !llmCalled || res.Answer != "Привет!" || res.speech != `<speaker voice="zahar">Привет!` {
		t.Fatalf("per-request markup failed: res=%+v err=%v", res, err)
	}
}

func TestTryFastPathUnitConversionAndMillimeters(t *testing.T) {
	if got := normalizeUnit("миллиметр"); got != "mm" {
		t.Fatalf("normalizeUnit(миллиметр) = %q, want mm", got)
	}
	if got := normalizeUnit("миллиметрах"); got != "mm" {
		t.Fatalf("normalizeUnit(миллиметрах) = %q, want mm", got)
	}
	if got := normalizeUnit("миль"); got != "mi" {
		t.Fatalf("normalizeUnit(миль) = %q, want mi", got)
	}
	for _, tc := range []struct{ q, want string }{
		{"25 миллиметров в сантиметры", "Это примерно 2,5 сантиметра."},
		{"10 сантиметров в миллиметры", "Это 100 миллиметров."},
		{"5 миль в километры", "Это примерно 8,05 километра."},
		{"1 дюйм в миллиметры", "Это примерно 25,4 миллиметра."},
	} {
		got, ok := tryFastPathAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || got != tc.want {
			t.Errorf("%q => (%q, %v), want %q", tc.q, got, ok, tc.want)
		}
	}
}
