package fastpath

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTimeDateYearAndCountdown(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	now := time.Date(2026, time.December, 27, 12, 15, 0, 0, msk)

	for _, q := range []string{
		"Который час?",
		"Алиса, сколько сейчас времени",
		"Сколько время",
		"Подскажи время в Питере",
		"Текущее время в Москве",
	} {
		got, ok := TryAt(q, "Europe/Moscow", now, nil)
		if !ok || got != "Сейчас двенадцать часов пятнадцать минут." {
			t.Errorf("%q => (%q, %v)", q, got, ok)
		}
	}

	exactHour := time.Date(2026, time.December, 27, 8, 0, 0, 0, msk)
	if got, ok := TryAt("который час", "Europe/Moscow", exactHour, nil); !ok || got != "Сейчас ровно восемь часов." {
		t.Fatalf("exact hour => (%q, %v)", got, ok)
	}

	femMin := time.Date(2026, time.December, 27, 21, 1, 0, 0, msk)
	if got, ok := TryAt("сколько времени", "Europe/Moscow", femMin, nil); !ok || got != "Сейчас двадцать один час одна минута." {
		t.Fatalf("feminine minute => (%q, %v)", got, ok)
	}

	// Non-local cities or cooking questions must NOT match.
	for _, q := range []string{
		"Сколько времени в Токио?",
		"Сколько времени варить яйца?",
	} {
		if got, ok := TryAt(q, "Europe/Moscow", now, nil); ok {
			t.Errorf("false positive time match on %q => %q", q, got)
		}
	}

	for _, q := range []string{"Какое сегодня число?", "Какой день недели", "Какая сегодня дата"} {
		got, ok := TryAt(q, "Europe/Moscow", now, nil)
		if !ok || got != "Сегодня воскресенье, двадцать седьмое декабря." {
			t.Errorf("%q => (%q, %v)", q, got, ok)
		}
	}

	if got, ok := TryAt("Какой сейчас год?", "Europe/Moscow", now, nil); !ok || got != "Сейчас 2026 год." {
		t.Fatalf("year => (%q, %v)", got, ok)
	}
	if got, ok := TryAt("Сколько дней осталось до Нового года?", "Europe/Moscow", now, nil); !ok || got != "До Нового года 5 дней." {
		t.Fatalf("new year countdown => (%q, %v)", got, ok)
	}

	// TryAtLocation honors an explicit location.
	utc := time.UTC
	if got, ok := TryAtLocation("Который час?", utc, now, nil); !ok || got != "Сейчас девять часов пятнадцать минут." {
		t.Fatalf("UTC location => (%q, %v)", got, ok)
	}
}

func TestMathAndPercentages(t *testing.T) {
	for _, tc := range []struct{ q, want string }{
		{"Сколько будет 15 умножить на 24?", "Будет 360."},
		{"посчитай два плюс два", "Четыре."},
		{"100 разделить на 4", "Двадцать пять."},
		{"15 процентов от 200", "Тридцать."},
		{"20% от 150", "Тридцать."},
		{"корень из 144", "Двенадцать."},
		{"квадратный корень из 81", "Девять."},
		{"корень из -9", "Квадратный корень из отрицательного числа не определён в вещественных числах."},
		{"10 / 0", "На ноль делить нельзя."},
		{"25 + 17", "Сорок два."},
		{"сколько будет 7 разделить на 2", "Будет 3,5."},
		{"пятнадцать умножить на три", "Сорок пять."},
		{"Сколько будет 5 на 5?", "Двадцать пять."},
		{"две тысячи двадцать шесть минус 26", "Будет 2000."},
	} {
		got, ok := TryAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || got != tc.want {
			t.Errorf("%q => (%q, %v), want %q", tc.q, got, ok, tc.want)
		}
	}
	if got, ok := TryAt("5 на 5", "Europe/Moscow", time.Now(), nil); ok {
		t.Fatalf("unexpected match on bare '5 на 5': %q", got)
	}
}

func TestUnitConversions(t *testing.T) {
	if got := NormalizeUnit("миллиметр"); got != "mm" {
		t.Fatalf("NormalizeUnit(миллиметр) = %q, want mm", got)
	}
	if got := NormalizeUnit("миллиметрах"); got != "mm" {
		t.Fatalf("NormalizeUnit(миллиметрах) = %q, want mm", got)
	}
	if got := NormalizeUnit("миль"); got != "mi" {
		t.Fatalf("NormalizeUnit(миль) = %q, want mi", got)
	}
	for _, tc := range []struct{ q, want string }{
		{"25 миллиметров в сантиметры", "Это примерно 2,5 сантиметра."},
		{"10 сантиметров в миллиметры", "Это 100 миллиметров."},
		{"1000 мм в метры", "Это 1 метр."},
		{"2 метра в миллиметры", "Это 2000 миллиметров."},
		{"5 миль в километры", "Это примерно 8,05 километра."},
		{"1 дюйм в миллиметры", "Это примерно 25,4 миллиметра."},
		{"25,4 мм в дюймы", "Это 1 дюйм."},
		{"0 градусов Цельсия в Фаренгейты", "Это 32 градуса Фаренгейта."},
		{"212 градусов Фаренгейта в Цельсии", "Это 100 градусов Цельсия."},
		{"10 фунтов в килограммы", "Это примерно 4,54 килограмма."},
		{"1 унция в граммы", "Это примерно 28,35 грамма."},
	} {
		got, ok := TryAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || got != tc.want {
			t.Errorf("%q => (%q, %v), want %q", tc.q, got, ok, tc.want)
		}
	}
}

func TestGreetingsGoodbyesThanksAndRandom(t *testing.T) {
	for _, tc := range []struct {
		q    string
		pool []string
	}{
		{"Привет", RepliesHello},
		{"Алиса, привет!", RepliesHello},
		{"Привет как дела", RepliesHowAreYou},
		{"Алиса, привет, как ты?", RepliesHowAreYou},
		{"Доброе утро, как дела", RepliesHowAreYou},
		{"Здравствуйте!", RepliesHelloFormal},
		{"Доброе утро", RepliesMorning},
		{"Добрый день", RepliesDay},
		{"Добрый вечер", RepliesEvening},
		{"Ты тут?", RepliesCheck},
		{"Как дела?", RepliesHowAreYou},
		{"Спасибо", RepliesThanks},
		{"Молодец", RepliesPraise},
		{"Спокойной ночи", RepliesGoodnight},
		{"До свидания", RepliesBye},
	} {
		got, ok := TryAt(tc.q, "Europe/Moscow", time.Now(), nil)
		if !ok || !slices.Contains(tc.pool, got) {
			t.Errorf("%q => (%q, %v), want one of %v", tc.q, got, ok, tc.pool)
		}
	}

	got, ok := TryAt("подбрось монетку", "Europe/Moscow", time.Now(), nil)
	if !ok || (got != "Выпал орёл." && got != "Выпала решка.") {
		t.Fatalf("coin => (%q, %v)", got, ok)
	}
	got, ok = TryAt("брось кубик", "Europe/Moscow", time.Now(), nil)
	if !ok || !strings.HasPrefix(got, "Выпало ") {
		t.Fatalf("dice => (%q, %v)", got, ok)
	}
	got, ok = TryAt("случайное число от 10 до 10", "Europe/Moscow", time.Now(), nil)
	if !ok || got != "Выпало число 10." {
		t.Fatalf("rand range => (%q, %v)", got, ok)
	}

	// Status requires statusFn; nil returns no match.
	if got, ok := TryAt("статус бриджа", "Europe/Moscow", time.Now(), nil); ok {
		t.Fatalf("status with nil statusFn should not match, got %q", got)
	}
	got, ok = TryAt("статус бриджа", "Europe/Moscow", time.Now(), func() (string, time.Duration) {
		return "gpt-6-luna", 2*time.Hour + 15*time.Minute
	})
	if !ok || !strings.Contains(got, "gpt-6-luna") || !strings.Contains(got, "2 часа 15 минут") {
		t.Fatalf("status => (%q, %v)", got, ok)
	}
}

func TestBareWakewordFastPath(t *testing.T) {
	Warm()
	inPool := func(ans string, pool []string) bool {
		for _, p := range pool {
			if ans == p {
				return true
			}
		}
		return false
	}
	for _, q := range []string{
		"Алиса",
		"Алиса?",
		"Алиса!",
		"Алиса алиса",
		"Алиса, Алиса!",
		"Слушай Алиса",
		"Слушай, Алиса?",
		"Эй Алиса",
		"Окей Алиса",
		"Яндекс",
		"Эй, Яндекс!",
	} {
		got, ok := TryAt(q, "Europe/Moscow", time.Now(), nil)
		if !ok || !inPool(got, RepliesCheck) {
			t.Errorf("TryAt(%q) = (%q, %v), want RepliesCheck hit", q, got, ok)
		}
	}
	if got, ok := TryAt("Алиса, привет", "Europe/Moscow", time.Now(), nil); !ok || !inPool(got, RepliesHello) {
		t.Errorf("TryAt(%q) = (%q, %v), want RepliesHello", "Алиса, привет", got, ok)
	}
	for _, q := range []string{
		"Алиса включи свет",
		"Алиса расскажи про космос",
		"Что такое Яндекс",
		"Кто такая Алиса",
	} {
		if got, ok := TryAt(q, "Europe/Moscow", time.Now(), nil); ok {
			t.Errorf("TryAt(%q) unexpectedly matched %q", q, got)
		}
	}
}

func TestCompoundThanksFastPath(t *testing.T) {
	Warm()
	for _, q := range []string{
		"да я поняла спасибо",
		"Да, я поняла, спасибо!",
		"да понял спасибо",
		"понятно спасибо",
		"всё понятно, спасибо",
		"спасибо от души",
		"огромное спасибо",
		"да спасибо",
		"Алиса, да, спасибо большое",
		"Хорошо, я понял, спасибо тебе большое",
		"Конечно, конечно, Алиса, спасибо",
		"Понятно, спасибо, Алиса!",
		"Огромное спасибо за помощь",
		"Благодарю тебя",
		"отлично спасибо",
	} {
		got, ok := TryAt(q, "Europe/Moscow", time.Now(), nil)
		if !ok || !slices.Contains(RepliesThanks, got) {
			t.Errorf("TryAt(%q) = (%q, %v), want RepliesThanks hit", q, got, ok)
		}
	}

	// Real questions, bare acknowledgements, and follow-up commands must NEVER be intercepted.
	for _, q := range []string{
		"да я поняла спасибо а сколько это стоит",
		"спасибо, включи музыку",
		"понятно спасибо а завтра он работает?",
		"да спасибо расскажи ещё про космос",
		"как сказать спасибо по-английски?",
		"почему говорят спасибо?",
		"кто придумал слово спасибо",
		"отлично, а какая завтра погода",
		"супер, поставь таймер на 5 минут",
		"да",
		"понятно",
		"спасибо?",
		"отлично?",
		"да ты права",
	} {
		if got, ok := TryAt(q, "Europe/Moscow", time.Now(), nil); ok {
			t.Errorf("TryAt(%q) unexpectedly matched %q", q, got)
		}
	}
}

func TestTryFastPathTrailingAliceVocative(t *testing.T) {
	msk := time.FixedZone("MSK", 3*3600)
	now := time.Date(2027, time.January, 2, 12, 30, 0, 0, msk)

	for _, q := range []string{
		"Который час, Алиса?",
		"Сколько будет 15 умножить на 17, Алиса",
		"Спасибо, Алиса!",
		"Привет, Алиса",
	} {
		if got, ok := TryAtLocation(q, msk, now, nil); !ok || got == "" {
			t.Errorf("TryAtLocation(%q) = (%q, %v), want fastpath match", q, got, ok)
		}
	}
	if got, ok := TryAtLocation("Алиса", msk, now, nil); !ok || got == "" {
		t.Errorf("bare Alice should still match fastpath, got (%q, %v)", got, ok)
	}
	for _, miss := range []string{
		"Расскажи мне про мультиварку, Алиса",
		"Расскажи про Алису",
		"Алиса, расскажи про космос",
		"Алиса, какая сегодня погода",
		"Слушай, Алиса, что приготовить на ужин",
		"Алиса, включи музыку",
	} {
		if IsBareWake(miss) {
			t.Errorf("IsBareWake(%q) = true, want false", miss)
		}
		if got, ok := TryAtLocation(miss, msk, now, nil); ok {
			t.Errorf("TryAtLocation(%q) unexpectedly matched %q", miss, got)
		}
	}
}

func BenchmarkTryFastPath(b *testing.B) {
	Warm()
	msk := time.FixedZone("MSK", 3*3600)
	now := time.Date(2026, time.December, 27, 12, 15, 0, 0, msk)

	cases := []struct {
		name string
		q    string
	}{
		{"Miss", "Расскажи подробно про квантовую запутанность"},
		{"Time", "Который час?"},
		{"Date", "Какое сегодня число?"},
		{"Math", "Сколько будет 15 умножить на 24?"},
		{"UnitMM", "25 миллиметров в сантиметры"},
		{"Greeting", "Привет!"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = TryAtLocation(tc.q, msk, now, nil)
			}
		})
	}
}
