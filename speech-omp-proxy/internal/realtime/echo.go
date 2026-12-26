package realtime

import "strings"

type echoAnalysis struct {
	full      bool
	mixed     bool
	remainder string
}

// analyzeEcho classifies a transcript against the assistant speech that was audible when speech began.
func analyzeEcho(transcript, assistant string) echoAnalysis {
	transcriptPhrase := normalizePhrase(transcript)
	assistantPhrase := normalizePhrase(assistant)
	if transcriptPhrase == "" || assistantPhrase == "" {
		return echoAnalysis{}
	}
	if strings.Contains(" "+assistantPhrase+" ", " "+transcriptPhrase+" ") {
		return echoAnalysis{full: true}
	}
	transcriptWords := strings.Fields(transcriptPhrase)
	assistantWords := strings.Fields(assistantPhrase)
	if analysis, ok := analyzeMixedEcho(transcriptWords, assistantWords); ok {
		return analysis
	}
	if len(transcriptWords) >= 2 && wordOverlap(transcriptWords, assistantWords) >= 0.65 {
		return echoAnalysis{full: true}
	}
	return echoAnalysis{}
}

func analyzeMixedEcho(transcriptWords []string, assistantWords []string) (echoAnalysis, bool) {
	runLength, runStart := longestCommonRun(transcriptWords, assistantWords)
	extraWords := len(transcriptWords) - runLength
	if extraWords < 1 || (runLength < requiredEchoRun(len(assistantWords)) && runLength < requiredTranscriptRun(len(transcriptWords))) {
		return echoAnalysis{}, false
	}
	remainderWords := remainingWords(transcriptWords, runStart, runLength)
	remainder := strings.Join(remainderWords, " ")
	if len(remainderWords) >= 2 || IsInterrupt(remainder) {
		return echoAnalysis{mixed: true, remainder: remainder}, true
	}
	return echoAnalysis{}, false
}

func requiredEchoRun(assistantWords int) int {
	minRun := 2
	if assistantWords < minRun {
		minRun = assistantWords
	}
	required := (assistantWords*4 + 4) / 5
	if required < minRun {
		return minRun
	}
	return required
}

func requiredTranscriptRun(transcriptWords int) int {
	required := (transcriptWords*3 + 4) / 5
	if required < 2 {
		return 2
	}
	return required
}

func longestCommonRun(first, second []string) (int, int) {
	bestLength := 0
	bestStart := 0
	previous := make([]int, len(second)+1)
	for i := 1; i <= len(first); i++ {
		current := make([]int, len(second)+1)
		for j := 1; j <= len(second); j++ {
			if first[i-1] != second[j-1] {
				continue
			}
			current[j] = previous[j-1] + 1
			if current[j] > bestLength {
				bestLength = current[j]
				bestStart = i - bestLength
			}
		}
		previous = current
	}
	return bestLength, bestStart
}

func remainingWords(words []string, start int, length int) []string {
	remaining := make([]string, 0, len(words)-length)
	remaining = append(remaining, words[:start]...)
	remaining = append(remaining, words[start+length:]...)
	return remaining
}

func wordOverlap(transcriptWords []string, assistantWords []string) float64 {
	assistantSet := make(map[string]struct{}, len(assistantWords))
	for _, word := range assistantWords {
		assistantSet[word] = struct{}{}
	}
	matched := 0
	for _, word := range transcriptWords {
		if _, found := assistantSet[word]; found {
			matched++
		}
	}
	return float64(matched) / float64(len(transcriptWords))
}
