package bridge

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/skrashevich/quasar-bridge/internal/playback"
)

type aliasPair struct {
	from string
	to   string
}

func compileAliasPairs(aliases map[string][]string) []aliasPair {
	if len(aliases) == 0 {
		return nil
	}
	var pairs []aliasPair
	for _, key := range slices.Sorted(maps.Keys(aliases)) {
		to := " " + strings.ToLower(key) + " "
		for _, alias := range aliases[key] {
			pairs = append(pairs, aliasPair{from: " " + strings.ToLower(alias) + " ", to: to})
		}
	}
	return pairs
}

// Exact plugin commands ignore wake words and courtesy markers but reject
// negation, quoted commands and trailing requests.
func normalizePhrase(text string, aliases map[string][]string) string {
	return normalizePhraseCompiled(text, compileAliasPairs(aliases))
}

func normalizePhraseCompiled(text string, pairs []aliasPair) string {
	text = strings.ToLower(strings.TrimSpace(text))
	text = strings.Trim(text, " ,.!?;:")
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, ",", " ")), " ")
	text = strings.TrimPrefix(text, "алиса ")
	text = strings.TrimPrefix(text, "alice ")
	text = strings.TrimPrefix(text, "пожалуйста ")
	text = strings.TrimPrefix(text, "please ")
	text = strings.TrimSuffix(text, " пожалуйста")
	text = strings.TrimSuffix(text, " please")
	if len(pairs) == 0 {
		return text
	}
	text = " " + text + " "
	for _, pair := range pairs {
		text = strings.ReplaceAll(text, pair.from, pair.to)
	}
	return strings.TrimSpace(text)
}

// hasVolumeHint is a zero-allocation UTF-8 pre-filter for Cyrillic "гром" or "тиш"
// (case-insensitive) so non-volume utterances skip all allocations in mediaVolumeAction.
func hasVolumeHint(s string) bool {
	// 'г'=D0 B3, 'Г'=D0 93; 'т'=D1 82, 'Т'=D0 A2.
	for i := 0; i+5 < len(s); i++ {
		b0, b1 := s[i], s[i+1]
		if b0 == 0xD0 && (b1 == 0xB3 || b1 == 0x93) {
			// Check "ром" ('р'=D1 80 / D0 A0, 'о'=D0 BE / D0 9E, 'м'=D0 BC / D0 9C)
			if i+7 < len(s) {
				r0, r1 := s[i+2], s[i+3]
				o0, o1 := s[i+4], s[i+5]
				m0, m1 := s[i+6], s[i+7]
				if ((r0 == 0xD1 && r1 == 0x80) || (r0 == 0xD0 && r1 == 0xA0)) &&
					o0 == 0xD0 && (o1 == 0xBE || o1 == 0x9E) &&
					m0 == 0xD0 && (m1 == 0xBC || m1 == 0x9C) {
					return true
				}
			}
		} else if (b0 == 0xD1 && b1 == 0x82) || (b0 == 0xD0 && b1 == 0xA2) {
			// Check "иш" ('и'=D0 B8 / D0 98, 'ш'=D1 88 / D0 A8)
			i0, i1 := s[i+2], s[i+3]
			s0, s1 := s[i+4], s[i+5]
			if i0 == 0xD0 && (i1 == 0xB8 || i1 == 0x98) &&
				((s0 == 0xD1 && s1 == 0x88) || (s0 == 0xD0 && s1 == 0xA8)) {
				return true
			}
		}
	}
	return false
}

func mediaVolumeAction(text string) string {
	if !hasVolumeHint(text) {
		return ""
	}
	text = strings.ToLower(strings.Trim(text, " ,.!?"))
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, ",", " ")), " ")
	text = strings.TrimPrefix(text, "алиса ")
	text = strings.TrimPrefix(text, "пожалуйста ")
	text = strings.TrimSuffix(text, " пожалуйста")
	switch text {
	case "громче", "погромче", "сделай громче", "прибавь громкость", "увеличь громкость":
		return "volume_up"
	case "тише", "потише", "сделай тише", "убавь громкость", "уменьши громкость":
		return "volume_down"
	default:
		return mediaVolumeCommand(text)
	}
}

func mediaCommand(text string) string {
	if command := playback.Command(text); command != "" {
		return command
	}
	return mediaVolumeAction(text)
}

func isVolumeAction(action string) bool {
	return action == "volume_up" || action == "volume_down" || strings.HasPrefix(action, "volume:")
}

func mediaVolumeCommand(text string) string {
	for _, prefix := range []string{"установи ", "поставь ", "сделай "} {
		text = strings.TrimPrefix(text, prefix)
	}
	value, ok := strings.CutPrefix(text, "громкость ")
	if !ok {
		return ""
	}
	value = strings.TrimPrefix(value, "на ")
	percent := false
	for _, suffix := range []string{" процентов", " процента", " процент", "%"} {
		if number, ok := strings.CutSuffix(value, suffix); ok {
			value = strings.TrimSpace(number)
			percent = true
			break
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		words := map[string]int{"ноль": 0, "нуль": 0, "один": 1, "два": 2, "три": 3, "четыре": 4, "пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10}
		var ok bool
		n, ok = words[value]
		if !ok {
			return ""
		}
	}
	if percent {
		if n < 0 || n > 100 {
			return ""
		}
	} else {
		if n < 0 || n > 10 {
			return ""
		}
		n *= 10
	}
	return "volume:" + strconv.Itoa(n)
}
