package chatserver

import (
	"context"
	"math/rand/v2"
	"time"
)

const (
	defaultProgressFirstDelay  = 1500 * time.Millisecond
	defaultProgressIntervalMin = 15 * time.Second
	defaultProgressIntervalMax = 22 * time.Second
)

const progressFlushMarker = "\u241e"

var progressPhrases = []string{
	"Working on it.",
	"Still working on it.",
	"Still digging into that.",
	"Making progress.",
	"Just a moment more.",
}

type streamProgress struct {
	service *Service
	writer  *sseWriter
	request Request
	id      string
	created int64
}

func (p *streamProgress) run(
	ctx context.Context,
	cancel context.CancelFunc,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)
	if p.request.Kind != "chat" || p.service.progressFirstDelay <= 0 {
		return
	}
	timer := time.NewTimer(p.service.progressFirstDelay)
	defer timer.Stop()
	phraseIndex := 0
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := p.writePhrase(phraseIndex); err != nil {
				cancel()
				return
			}
			phraseIndex++
			timer.Reset(p.service.nextProgressDelay())
		}
	}
}

func (p *streamProgress) writePhrase(index int) error {
	phrase := progressPhrases[index%len(progressPhrases)] + progressFlushMarker + " "
	chunk := buildContentDeltaChunk(p.id, p.created, p.request.Model, phrase)
	return writeSSEChunk(p.writer, chunk)
}

func (s *Service) nextProgressDelay() time.Duration {
	minDelay := s.progressIntervalMin
	maxDelay := s.progressIntervalMax
	if minDelay <= 0 {
		minDelay = defaultProgressIntervalMin
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	if maxDelay == minDelay {
		return minDelay
	}
	span := int64(maxDelay-minDelay) + 1
	return minDelay + time.Duration(rand.Int64N(span))
}
