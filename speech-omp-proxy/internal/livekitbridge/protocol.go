package livekitbridge

import (
	"encoding/binary"
	"fmt"
	"regexp"
	"time"

	"github.com/livekit/media-sdk"
)

var validNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

const (
	pcmSampleRate = 24000
	pcmChannels   = 1
	voiceTopic    = "omp.voice"
	maxEventBytes = 4 << 20
)

type clientEvent struct {
	Type       string `json:"type"`
	Audio      string `json:"audio"`
	ResponseID string `json:"response_id"`
}

type agentEvent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Speaking bool   `json:"speaking"`
}

type responseState struct {
	id                  string
	itemID              string
	transcript          string
	transcriptDeltaSent bool
	transcriptDone      bool
	lastSound           time.Time
}

func decodePCM16(data []byte) (media.PCM16Sample, error) {
	if len(data) == 0 || len(data)%2 != 0 {
		return nil, fmt.Errorf("PCM16 audio must contain an even number of bytes")
	}
	samples := make(media.PCM16Sample, len(data)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(data[i*2:]))
	}
	return samples, nil
}

func encodePCM16(samples media.PCM16Sample) []byte {
	data := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(data[i*2:], uint16(sample))
	}
	return data
}

func samplePeak(samples media.PCM16Sample) int {
	peak := 0
	for _, sample := range samples {
		value := int(sample)
		if value < 0 {
			value = -value
		}
		if value > peak {
			peak = value
		}
	}
	return peak
}

func isAudible(samples media.PCM16Sample) bool {
	return samplePeak(samples) > 180
}
