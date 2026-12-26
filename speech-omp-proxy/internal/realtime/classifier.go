package realtime

import (
	"regexp"
	"strings"
	"unicode"
)

// interruptPhrase matches only a whole utterance, never a phrase inside a sentence.
var interruptPhrase = regexp.MustCompile(
	`^(?:(?:hey|ok|okay|please|just|no|wait|can you|could you|would you) )*` +
		`(?:stop(?: (?:it|that|talking|speaking|now|right now|please|everything))?` +
		`|cancel(?: (?:it|that|this|now|please))?` +
		`|abort(?: (?:it|that|now|please))?` +
		`|never mind(?: it)?` +
		`|forget (?:it|about it)` +
		`|(?:hang|hold) on(?: a (?:second|sec|moment|minute))?` +
		`|wait(?: a (?:second|sec|moment|minute))?)` +
		`(?: (?:please|now|right now|thanks|thank you))*$`,
)

// IsInterrupt reports whether text is a standalone interrupt command.
func IsInterrupt(text string) bool {
	normalized := normalizePhrase(text)
	if normalized == "" {
		return false
	}
	return interruptPhrase.MatchString(normalized)
}

func normalizePhrase(text string) string {
	var builder strings.Builder
	for _, symbol := range strings.ToLower(text) {
		if unicode.IsLetter(symbol) || unicode.IsDigit(symbol) {
			builder.WriteRune(symbol)
			continue
		}
		builder.WriteByte(' ')
	}
	return strings.Join(strings.Fields(builder.String()), " ")
}
