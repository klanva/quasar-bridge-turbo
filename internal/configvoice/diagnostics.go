package configvoice

import (
	"regexp"
	"strings"
	"sync"
)

var getDiagnosticsCommand = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^(?:алиса[,\s]+)?(?:пожалуйста[,\s]+)?(включи|выключи|отключи)\s+веб[-\s]*интерфейс(?:[,\s]+пожалуйста)?[.!?,\s]*$`)
})

// DiagnosticsCommand accepts a whole command and never inherits dialogue context.
// Discussion, quoted commands and combined requests do not change web access.
func DiagnosticsCommand(text string) (enabled, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.Contains(strings.ToLower(trimmed), "веб") {
		return false, false
	}
	match := getDiagnosticsCommand().FindStringSubmatch(trimmed)
	if match == nil {
		return false, false
	}
	return strings.EqualFold(match[1], "включи"), true
}
