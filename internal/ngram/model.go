// Package ngram routes standalone Russian utterances using quantized
// multinomial logistic regression over hashed character 3–5-grams.
package ngram

import (
	_ "embed"
	"math"
	"math/bits"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:generate go run ./train
//go:embed weights.i8
var weights string

//go:embed effort.i8
var effortWeights string

const Buckets = 32768
const Scale = 24

var Labels = [...]string{"llm", "home", "yandex"}

// compactWeights3 stores only non-zero weight rows of a 3-class Buckets table
// using a 4 KiB presence bitset + 1 KiB prefix-popcount index + packed dense
// array (~15.7 KiB total vs 98 KiB sparse table), keeping lookups inside L1D.
type compactWeights3 struct {
	mask   [Buckets / 64]uint64
	prefix [Buckets / 64]uint16
	dense  [][3]int8
}

// compactWeights2 is the 2-class counterpart for effortWeights (~10.5 KiB vs 65.5 KiB).
type compactWeights2 struct {
	mask   [Buckets / 64]uint64
	prefix [Buckets / 64]uint16
	dense  [][2]int8
}

var (
	routeTableOnce  sync.Once
	routeTable      compactWeights3
	effortTableOnce sync.Once
	effortTable     compactWeights2
)

func getRouteTable() *compactWeights3 {
	routeTableOnce.Do(func() {
		if len(weights) != Buckets*3 {
			return
		}
		var count uint16
		dense := make([][3]int8, 0, 4096)
		for wordIdx := range Buckets / 64 {
			routeTable.prefix[wordIdx] = count
			var m uint64
			base := wordIdx * 64
			for bit := range 64 {
				off := (base + bit) * 3
				w0, w1, w2 := int8(weights[off]), int8(weights[off+1]), int8(weights[off+2])
				if (w0 | w1 | w2) != 0 {
					m |= uint64(1) << uint(bit)
					dense = append(dense, [3]int8{w0, w1, w2})
					count++
				}
			}
			routeTable.mask[wordIdx] = m
		}
		routeTable.dense = dense
	})
	return &routeTable
}

func getEffortTable() *compactWeights2 {
	effortTableOnce.Do(func() {
		if len(effortWeights) != Buckets*2 {
			return
		}
		var count uint16
		dense := make([][2]int8, 0, 3072)
		for wordIdx := range Buckets / 64 {
			effortTable.prefix[wordIdx] = count
			var m uint64
			base := wordIdx * 64
			for bit := range 64 {
				off := (base + bit) * 2
				w0, w1 := int8(effortWeights[off]), int8(effortWeights[off+1])
				if (w0 | w1) != 0 {
					m |= uint64(1) << uint(bit)
					dense = append(dense, [2]int8{w0, w1})
					count++
				}
			}
			effortTable.mask[wordIdx] = m
		}
		effortTable.dense = dense
	})
	return &effortTable
}

// fastLowerAlphaNum classifies a rune and returns its lowercased form plus
// whether it is a letter or digit (matching unicode.IsLetter || unicode.IsDigit
// on strings.ToLower). Fast-paths ASCII and Cyrillic to avoid unicode tables.
func fastLowerAlphaNum(r rune) (lower rune, isWord bool, isDigit bool) {
	if r < utf8.RuneSelf {
		switch {
		case r >= 'a' && r <= 'z':
			return r, true, false
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A'), true, false
		case r >= '0' && r <= '9':
			return r, true, true
		default:
			return r, false, false
		}
	}
	if r >= 'а' && r <= 'я' {
		return r, true, false
	}
	if r >= 'А' && r <= 'Я' {
		return r + ('а' - 'А'), true, false
	}
	if r == 'ё' || r == 'Ё' {
		return 'ё', true, false
	}
	if unicode.IsLetter(r) {
		return unicode.ToLower(r), true, false
	}
	if unicode.IsDigit(r) {
		return r, true, true
	}
	return r, false, false
}

// ngramTable tracks per-bucket n-gram counts in a stack-allocated open-addressed
// hash table (4 KiB on stack, 0 heap allocs for <=768 distinct n-grams), spilling
// cleanly to a Go map only for unusually long texts.
const ngramStackSlots = 1024
const ngramStackMask = ngramStackSlots - 1
const ngramStackLimit = 768

type ngramCounter struct {
	keys    [ngramStackSlots]uint16 // stores bucket+1; 0 means empty
	cnts    [ngramStackSlots]uint16
	used    int
	squares int
	spill   map[int]int
}

func (c *ngramCounter) add(k int) {
	if c.spill != nil {
		old := c.spill[k]
		c.squares += 2*old + 1
		c.spill[k] = old + 1
		return
	}
	tag := uint16(k + 1)
	idx := k & ngramStackMask
	for {
		cur := c.keys[idx]
		if cur == tag {
			old := int(c.cnts[idx])
			c.squares += 2*old + 1
			if old < 0xFFFF {
				c.cnts[idx] = uint16(old + 1)
				return
			}
			c.promoteToSpill()
			c.spill[k] = old + 1
			return
		}
		if cur == 0 {
			if c.used >= ngramStackLimit {
				c.promoteToSpill()
				old := c.spill[k]
				c.squares += 2*old + 1
				c.spill[k] = old + 1
				return
			}
			c.keys[idx] = tag
			c.cnts[idx] = 1
			c.used++
			c.squares++
			return
		}
		idx = (idx + 1) & ngramStackMask
	}
}

func (c *ngramCounter) promoteToSpill() {
	m := make(map[int]int, c.used*2)
	for i := range ngramStackSlots {
		if c.keys[i] != 0 {
			m[int(c.keys[i]-1)] = int(c.cnts[i])
		}
	}
	c.spill = m
}

func Features(text string) (map[int]int, float64) {
	counts := map[int]int{}
	var squares int
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		word := []rune(" " + strings.ReplaceAll(w, "ё", "е") + " ")
		for i := range word {
			h := uint32(2166136261)
			for j, c := range word[i:min(i+5, len(word))] {
				h = (h ^ uint32(c)) * 16777619
				if j >= 2 {
					k := int(h^(h>>16)) & (Buckets - 1)
					squares += 2*counts[k] + 1
					counts[k]++
				}
			}
		}
	}
	return counts, math.Sqrt(float64(squares))
}

func Predict(text string) (string, float64) {
	return predictRoute(text)
}

func predictRoute(text string) (string, float64) {
	if len(text) > 2048 || len(weights) != Buckets*3 {
		return "unknown", 0
	}
	tbl := getRouteTable()
	var counter ngramCounter
	var sums [3]int
	var wordStack [64]rune
	word := wordStack[:1]
	word[0] = ' '

	flushWord := func() {
		if len(word) <= 1 {
			return
		}
		word = append(word, ' ')
		n := len(word)
		for i := range n {
			h := uint32(2166136261)
			end := i + 5
			if end > n {
				end = n
			}
			for j := i; j < end; j++ {
				h = (h ^ uint32(word[j])) * 16777619
				if j-i >= 2 {
					k := int(h^(h>>16)) & (Buckets - 1)
					counter.add(k)
					wIdx := k >> 6
					bit := uint(k & 63)
					m := tbl.mask[wIdx]
					if m&(uint64(1)<<bit) != 0 {
						di := int(tbl.prefix[wIdx]) + bits.OnesCount64(m&((uint64(1)<<bit)-1))
						w := tbl.dense[di]
						sums[0] += int(w[0])
						sums[1] += int(w[1])
						sums[2] += int(w[2])
					}
				}
			}
		}
		word = word[:1]
	}

	for i := 0; i < len(text); {
		var r rune
		var size int
		if b := text[i]; b < utf8.RuneSelf {
			r, size = rune(b), 1
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
		}
		i += size
		lower, isWord, _ := fastLowerAlphaNum(r)
		if isWord {
			if lower == 'ё' {
				lower = 'е'
			}
			word = append(word, lower)
		} else {
			flushWord()
		}
	}
	flushWord()

	if counter.squares == 0 {
		return "unknown", 0
	}
	norm := math.Sqrt(float64(counter.squares))
	best := 0
	if sums[1] > sums[best] {
		best = 1
	}
	if sums[2] > sums[best] {
		best = 2
	}
	inv := 1 / (Scale * norm)
	denom := math.Exp(float64(sums[0]-sums[best])*inv) +
		math.Exp(float64(sums[1]-sums[best])*inv) +
		math.Exp(float64(sums[2]-sums[best])*inv)
	return Labels[best], 1 / denom
}

func predictEffort(text string) (string, float64) {
	if len(text) > 2048 || len(effortWeights) != Buckets*2 {
		return "unknown", 0
	}
	tbl := getEffortTable()
	var counter ngramCounter
	var sums [2]int
	var wordStack [64]rune
	word := wordStack[:1]
	word[0] = ' '

	flushWord := func() {
		if len(word) <= 1 {
			return
		}
		word = append(word, ' ')
		n := len(word)
		for i := range n {
			h := uint32(2166136261)
			end := i + 5
			if end > n {
				end = n
			}
			for j := i; j < end; j++ {
				h = (h ^ uint32(word[j])) * 16777619
				if j-i >= 2 {
					k := int(h^(h>>16)) & (Buckets - 1)
					counter.add(k)
					wIdx := k >> 6
					bit := uint(k & 63)
					m := tbl.mask[wIdx]
					if m&(uint64(1)<<bit) != 0 {
						di := int(tbl.prefix[wIdx]) + bits.OnesCount64(m&((uint64(1)<<bit)-1))
						w := tbl.dense[di]
						sums[0] += int(w[0])
						sums[1] += int(w[1])
					}
				}
			}
		}
		word = word[:1]
	}

	for i := 0; i < len(text); {
		var r rune
		var size int
		if b := text[i]; b < utf8.RuneSelf {
			r, size = rune(b), 1
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
		}
		i += size
		lower, isWord, _ := fastLowerAlphaNum(r)
		if isWord {
			if lower == 'ё' {
				lower = 'е'
			}
			word = append(word, lower)
		} else {
			flushWord()
		}
	}
	flushWord()

	if counter.squares == 0 {
		return "unknown", 0
	}
	norm := math.Sqrt(float64(counter.squares))
	inv := 1 / (Scale * norm)
	if sums[1] > sums[0] {
		return "simple", 1 / (1 + math.Exp(float64(sums[0]-sums[1])*inv))
	}
	return "default", 1 / (1 + math.Exp(float64(sums[1]-sums[0])*inv))
}

func isSimpleCountUnit(b []byte) bool {
	switch string(b) {
	case "строку", "строки", "строчек", "строчки", "строк", "слова", "слов", "предложения", "предложений", "шутки", "шуток", "стиха", "стихов":
		return true
	}
	return false
}

func isComplexStopWord(b []byte) bool {
	switch string(b) {
	case "и", "но", "если", "чтобы", "подробно", "подробнее", "докажи", "реши", "вычисли", "сравни", "проанализируй", "код", "план", "задачу", "сложный", "сложную", "условия", "лекарство", "налог", "договор":
		return true
	}
	return false
}

// Simple scores complexity independently of the destination classifier.
// Be conservative on long, mixed, numeric and out-of-domain requests.
func Simple(text string) bool {
	if len(text) == 0 || len(text) > 320 || len(effortWeights) != Buckets*2 {
		return false
	}
	// Single-pass UTF-8 scan: validates whitespace field count (<=10), math
	// operators, digit-unit pairs, complexity stop-words, and accumulates the
	// effort n-gram score with zero heap allocations.
	tbl := getEffortTable()
	var counter ngramCounter
	var sums [2]int
	var wordStack [64]rune
	word := wordStack[:1]
	word[0] = ' '
	var rawStack [128]byte
	raw := rawStack[:0]

	wsFields := 0
	inWSField := false
	wordHasDigit := false
	countSeen := false
	expectUnit := false

	flushWord := func() bool {
		if len(word) <= 1 {
			return true
		}
		if expectUnit {
			if !isSimpleCountUnit(raw) {
				return false
			}
			expectUnit = false
			countSeen = true
		}
		if wordHasDigit {
			if countSeen || len(raw) != 1 {
				return false
			}
			expectUnit = true
		}
		if isComplexStopWord(raw) {
			return false
		}
		word = append(word, ' ')
		n := len(word)
		for i := range n {
			h := uint32(2166136261)
			end := i + 5
			if end > n {
				end = n
			}
			for j := i; j < end; j++ {
				h = (h ^ uint32(word[j])) * 16777619
				if j-i >= 2 {
					k := int(h^(h>>16)) & (Buckets - 1)
					counter.add(k)
					wIdx := k >> 6
					bit := uint(k & 63)
					m := tbl.mask[wIdx]
					if m&(uint64(1)<<bit) != 0 {
						di := int(tbl.prefix[wIdx]) + bits.OnesCount64(m&((uint64(1)<<bit)-1))
						w := tbl.dense[di]
						sums[0] += int(w[0])
						sums[1] += int(w[1])
					}
				}
			}
		}
		word = word[:1]
		raw = raw[:0]
		wordHasDigit = false
		return true
	}

	for i := 0; i < len(text); {
		var r rune
		var size int
		if b := text[i]; b < utf8.RuneSelf {
			r, size = rune(b), 1
			if b == '=' || b == '+' || b == '*' || b == '/' || b == '%' {
				return false
			}
			if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f' {
				inWSField = false
			} else if !inWSField {
				inWSField = true
				wsFields++
				if wsFields > 10 {
					return false
				}
			}
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				inWSField = false
			} else if !inWSField {
				inWSField = true
				wsFields++
				if wsFields > 10 {
					return false
				}
			}
		}
		i += size

		lower, isWord, isDigit := fastLowerAlphaNum(r)
		if isWord {
			if isDigit {
				wordHasDigit = true
			}
			raw = utf8.AppendRune(raw, lower)
			if lower == 'ё' {
				lower = 'е'
			}
			word = append(word, lower)
		} else {
			if !flushWord() {
				return false
			}
		}
	}
	if !flushWord() || expectUnit || counter.squares == 0 {
		return false
	}
	if sums[1] <= sums[0] {
		return false
	}
	norm := math.Sqrt(float64(counter.squares))
	score := 1 / (1 + math.Exp(float64(sums[0]-sums[1])/(Scale*norm)))
	return score >= .90
}

func predict(text, w string, labels []string) (string, float64) {
	if len(labels) == 3 && w == weights && labels[0] == Labels[0] && labels[1] == Labels[1] && labels[2] == Labels[2] {
		return predictRoute(text)
	}
	if len(labels) == 2 && w == effortWeights && labels[0] == "default" && labels[1] == "simple" {
		return predictEffort(text)
	}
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
