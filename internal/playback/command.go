// Package playback recognizes direct controls for the current music queue.
package playback

import (
	"bytes"
	"regexp"
	"sync"
	"unicode"
	"unicode/utf8"
)

type commandRule struct {
	action  string
	pattern *regexp.Regexp
}

var getCommands = sync.OnceValue(func() []commandRule {
	return []commandRule{
		{"next", regexp.MustCompile(`^(?:(?:включи|поставь|переключи|перейди|переключись)(?: на)? )?(?:следующий(?: трек)?|следующую (?:песню|композицию)|следующая (?:песня|композиция)|дальше|вперед)$`)},
		{"previous", regexp.MustCompile(`^(?:(?:включи|поставь|верни|переключи|перейди|переключись)(?: на)? )?(?:предыдущий(?: трек)?|предыдущую (?:песню|композицию)|предыдущая (?:песня|композиция)|назад)$`)},
		{"pause", regexp.MustCompile(`^(?:пауза|(?:поставь|поставьте)(?: (?:музыку|песню|трек|воспроизведение))? на паузу|приостанови(?: (?:музыку|песню|трек|воспроизведение))?)$`)},
		{"resume", regexp.MustCompile(`^(?:(?:продолжи|продолжим|продолжай|возобнови)(?: (?:музыку|песню|трек|воспроизведение))?|сними(?: (?:музыку|песню|трек))? с паузы)$`)},
		{"stop", regexp.MustCompile(`^(?:хватит|стоп|останови(?: (?:музыку|песню|трек|воспроизведение))?|выключи (?:музыку|песню|трек|радио))$`)},
		{"restart", regexp.MustCompile(`^(?:сначала|начни(?: (?:песню|трек|музыку))? сначала|включи(?: текущий)? (?:трек|песню) сначала|повтори (?:трек|песню))$`)},
	}
})

var playbackHints = [...][]byte{
	[]byte("пауз"), []byte("дальше"), []byte("вперед"), []byte("назад"),
	[]byte("следующ"), []byte("предыдущ"), []byte("приостанови"),
	[]byte("продолж"), []byte("возобнови"), []byte("хватит"),
	[]byte("стоп"), []byte("останови"), []byte("выключи"),
	[]byte("сначала"), []byte("повтори"),
}

func hasPlaybackHint(b []byte) bool {
	for i := range playbackHints {
		if bytes.Contains(b, playbackHints[i]) {
			return true
		}
	}
	return false
}

func Command(text string) string {
	if len(text) == 0 || len(text) > 192 {
		return ""
	}
	// Single-pass stack normalization: lowercase, punctuation -> space, ё -> е, collapse whitespace.
	var stack [192]byte
	buf := stack[:0]
	needSpace := false
	for i := 0; i < len(text); {
		var r rune
		var size int
		if b := text[i]; b < utf8.RuneSelf {
			r, size = rune(b), 1
			if b >= 'A' && b <= 'Z' {
				r = rune(b + ('a' - 'A'))
			}
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
			if r >= 'А' && r <= 'Я' {
				r += 'а' - 'А'
			} else if r == 'ё' || r == 'Ё' {
				r = 'е'
			} else {
				r = unicode.ToLower(r)
			}
		}
		i += size
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			if len(buf) > 0 {
				needSpace = true
			}
			continue
		}
		if needSpace {
			buf = append(buf, ' ')
			needSpace = false
		}
		buf = utf8.AppendRune(buf, r)
	}
	if len(buf) == 0 || !hasPlaybackHint(buf) {
		return ""
	}
	if bytes.Equal(buf, []byte("алиса")) {
		return ""
	}
	if rest, ok := bytes.CutPrefix(buf, []byte("алиса ")); ok {
		buf = rest
	}
	if bytes.Equal(buf, []byte("пожалуйста")) {
		return ""
	}
	if rest, ok := bytes.CutPrefix(buf, []byte("пожалуйста ")); ok {
		buf = rest
	}
	if rest, ok := bytes.CutSuffix(buf, []byte(" пожалуйста")); ok {
		buf = rest
	}
	if len(buf) == 0 {
		return ""
	}
	s := string(buf)
	for _, c := range getCommands() {
		if c.pattern.MatchString(s) {
			return c.action
		}
	}
	return ""
}
