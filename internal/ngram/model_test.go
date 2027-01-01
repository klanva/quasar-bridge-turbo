package ngram

import (
	"math"
	"strings"
	"testing"
)

func TestPredict(t *testing.T) {
	for _, tc := range []struct{ text, route string }{
		{"Привет!", "yandex"}, {"Сочини короткую сказку о роботе", "llm"}, {"Сочни короткую сказку о роботи", "llm"}, {"включи свет в кабинете", "home"}, {"поставь таймер на десять минут", "yandex"}, {"напиши программу на Python", "llm"}, {"объясни почему небо голубое", "yandex"}, {"", "unknown"}, {"......", "unknown"}, {strings.Repeat("я", 2049), "unknown"},
	} {
		got, v := Predict(tc.text)
		t.Logf("%.3f %s %s", v, got, tc.text[:min(len(tc.text), 96)])
		if got != tc.route || v < 0 || v > 1 {
			t.Errorf("want %s, got %s", tc.route, got)
		}
	}
}

func TestCompactZeroAllocParity(t *testing.T) {
	refPredict := func(text, w string, labels []string) (string, float64) {
		if len(text) > 2048 || len(w) != Buckets*len(labels) {
			return "unknown", 0
		}
		counts, norm := Features(text)
		if norm == 0 {
			return "unknown", 0
		}
		sums := make([]int, len(labels))
		for key, count := range counts {
			for i := range sums {
				sums[i] += count * int(int8(w[len(labels)*key+i]))
			}
		}
		best := 0
		for i, v := range sums {
			if v > sums[best] {
				best = i
			}
		}
		var denom float64
		for _, v := range sums {
			denom += math.Exp(float64(v-sums[best]) / (Scale * norm))
		}
		return labels[best], 1 / denom
	}

	samples := []string{
		"", "   ", "......", "Привет!", "ПРИВЕТ, КАК ДЕЛА?",
		"Сочини короткую сказку о роботе", "Сочини 2 строчки про ежа и ёжика",
		"Сочини 2 строчки про кота", "Сочини 2", "Сочини 2 3 строчки",
		"Ёлка зелёная в тёплом доме ЁЖИК", "включи свет в кабинете",
		"напиши программу на Python 3.12", "объясни почему небо голубое",
		"Сравни два варианта и объясни подробно", "Реши 5 + 7 = 12",
		strings.Repeat("очень длинное предложение для проверки переполнения стековой таблицы ", 20),
	}
	effortLabels := []string{"default", "simple"}
	for _, s := range samples {
		gotR, gotV := Predict(s)
		wantR, wantV := refPredict(s, weights, Labels[:])
		if gotR != wantR || math.Abs(gotV-wantV) > 1e-12 {
			t.Errorf("Predict(%q): got (%s, %.15f), want (%s, %.15f)", s, gotR, gotV, wantR, wantV)
		}
		gotER, gotEV := predict(s, effortWeights, effortLabels)
		wantER, wantEV := refPredict(s, effortWeights, effortLabels)
		if gotER != wantER || math.Abs(gotEV-wantEV) > 1e-12 {
			t.Errorf("effort(%q): got (%s, %.15f), want (%s, %.15f)", s, gotER, gotEV, wantER, wantEV)
		}
	}

	// Verify 0 heap allocations on typical voice queries.
	_, _ = Predict("прогрев")
	_ = Simple("Сочини 2 строчки про кота")
	if allocs := testing.AllocsPerRun(100, func() {
		Predict("сочини короткую сказку о роботе")
	}); allocs != 0 {
		t.Errorf("Predict allocs/op = %.1f, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		Simple("Сочини 2 строчки про кота")
	}); allocs != 0 {
		t.Errorf("Simple allocs/op = %.1f, want 0", allocs)
	}
}

func BenchmarkPredict(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		Predict("сочини короткую сказку о роботе")
	}
}

func BenchmarkSimple(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		Simple("Сочини 2 строчки про кота")
	}
}
