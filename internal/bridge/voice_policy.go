package bridge

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/skrashevich/quasar-bridge/internal/dialogue"
)

// VoicePolicy is immutable for a connection. A change reopens the connection,
// so old stream IDs can never become eligible for forwarding under a new rule.
type VoicePolicy struct {
	Mode     string      `json:"mode"`
	Language string      `json:"language"`
	Rules    []VoiceRule `json:"rules"`

	compiled         bool
	compiledMode     string
	compiledRulesLen int
	hasPrivate       bool
	isOffline        bool
}

type VoiceRule struct {
	Word     string `json:"word"`
	Mode     string `json:"mode"`
	Language string `json:"language"`

	compiledWord string
	compiledTag  string
}

const (
	VoiceCloud   = "yandex"
	VoiceText    = "local"
	VoiceOffline = "offline"
)

var getVoiceLanguageRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8}){0,3}$`)
})

// Prepare returns a copy of VoicePolicy with precomputed O(1) private/offline
// flags and wakeword UUID tags so per-frame audio hot paths avoid rule scans
// and SHA-1 UUID hashing.
func (p VoicePolicy) Prepare() VoicePolicy {
	out := p
	if len(p.Rules) > 0 {
		out.Rules = slices.Clone(p.Rules)
		for i := range out.Rules {
			out.Rules[i].compiledWord = out.Rules[i].Word
			out.Rules[i].compiledTag = stationWakewordTag(out.Rules[i].Word)
		}
	}
	hasPriv := out.Mode != "" && out.Mode != VoiceCloud
	allOffline := out.Mode == VoiceOffline
	for _, r := range out.Rules {
		if r.Mode != VoiceCloud {
			hasPriv = true
		}
		if r.Mode != VoiceOffline {
			allOffline = false
		}
	}
	out.compiled = true
	out.compiledMode = out.Mode
	out.compiledRulesLen = len(out.Rules)
	out.hasPrivate = hasPriv
	out.isOffline = allOffline
	return out
}

func (p VoicePolicy) Validate() error {
	if len(p.Rules) > 64 {
		return errors.New("Слишком много правил распознавания.")
	}
	langRE := getVoiceLanguageRE()
	seen := map[string]bool{}
	for i := -1; i < len(p.Rules); i++ {
		mode, lang := p.Mode, p.Language
		if i >= 0 {
			r := p.Rules[i]
			tag := r.compiledTag
			if tag == "" || r.compiledWord != r.Word {
				tag = stationWakewordTag(r.Word)
			}
			if strings.TrimSpace(r.Word) != r.Word || seen[strings.ToLower(r.Word)] || r.Word == "" || len(r.Word) > 128 || strings.ContainsAny(r.Word, "\r\n\x00") || seen[tag] {
				return errors.New("Укажите разные непустые идентификаторы слов активации.")
			}
			seen[strings.ToLower(r.Word)] = true
			seen[tag] = true
			mode, lang = r.Mode, r.Language
		}
		if (mode != VoiceCloud && mode != VoiceText && mode != VoiceOffline) || !langRE.MatchString(lang) {
			return errors.New("Проверьте режим распознавания и код языка.")
		}
	}
	return nil
}
func (p VoicePolicy) selectInput(tag, phrase string) VoiceRule {
	if tag != "" {
		for _, r := range p.Rules {
			rTag := r.compiledTag
			if rTag == "" || r.compiledWord != r.Word {
				rTag = stationWakewordTag(r.Word)
			}
			if tag == r.Word || tag == rTag {
				return r
			}
		}
	}
	if phrase != "" {
		trimmed := strings.TrimSpace(phrase)
		for _, r := range p.Rules {
			if strings.EqualFold(trimmed, r.Word) {
				return r
			}
		}
	}
	return VoiceRule{Mode: p.Mode, Language: p.Language}
}
func (p VoicePolicy) privateInput() bool {
	if p.compiled && p.compiledMode == p.Mode && p.compiledRulesLen == len(p.Rules) {
		return p.hasPrivate
	}
	if p.Mode != "" && p.Mode != VoiceCloud {
		return true
	}
	for _, r := range p.Rules {
		if r.Mode != VoiceCloud {
			return true
		}
	}
	return false
}
func (p VoicePolicy) Offline() bool {
	if p.compiled && p.compiledMode == p.Mode && p.compiledRulesLen == len(p.Rules) {
		return p.isOffline
	}
	if p.Mode != VoiceOffline {
		return false
	}
	for _, r := range p.Rules {
		if r.Mode != VoiceOffline {
			return false
		}
	}
	return true
}

// Only explicit, local plugin actions are eligible. In particular do not run
// the classifier, a cloud fallback, dialogue memory or an external command.
func (e *Engine) resolveOffline(ctx context.Context, text string) (Resolution, error) {
	tag, _ := ctx.Value(wakewordTagKey{}).(string)
	policy := e.policy()
	if decision, ok := policy.match(text, tag); ok && decision.Route == "command" {
		cmd := policy.commands[decision.Command]
		if cmd != nil && cmd.Plugin != nil && cmd.Plugin.Offline {
			// Bypass Decide's normal append policy. Offline speech must never
			// become context for a subsequent online request.
			decision.handler = cmd
			if cmd.Plugin.Dialogue == dialogue.Reset {
				decision.actionMode = dialogue.Reset
			}
			return e.ResolveDecision(ctx, text, decision)
		}
	}
	return Resolution{Route: "offline", Answer: "Нет подходящей локальной команды."}, nil
}
