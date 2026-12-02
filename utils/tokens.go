package utils

import "unicode"

// EstimateTokens returns an approximate token count for a string: one word per
// token, split on whitespace. claude.ai never reports token counts, so a word
// count is the dashboard/usage heuristic.
func EstimateTokens(parts ...string) int {
	count, inWord := 0, false
	for _, s := range parts {
		for _, r := range s {
			if unicode.IsSpace(r) {
				inWord = false
			} else if !inWord {
				count++
				inWord = true
			}
		}
	}
	return count
}

// EstimatePromptTokens counts the input side, which already carries system
// messages and role prefixes through ProcessMessages.
func EstimatePromptTokens(prompt string) int {
	return EstimateTokens(prompt)
}

// EstimateCompletionTokens counts the output side from the streamed assistant
// text, including the thinking and code-fence decorations HandleResponse adds.
func EstimateCompletionTokens(parts ...string) int {
	return EstimateTokens(parts...)
}
