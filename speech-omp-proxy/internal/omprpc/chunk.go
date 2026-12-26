package omprpc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

const maxReassembledBytes = 64 << 20

// ChunkDecoder reassembles protocol-v2 rpc_chunk frames into decoded JSON objects.
type ChunkDecoder struct {
	chunkID    string
	count      int
	byteLength int
	nextIndex  int
	parts      [][]byte
}

type chunkHeader struct {
	chunkID    string
	index      int
	count      int
	byteLength int
	data       string
}

// Push consumes one frame and returns a complete frame once a chunk run finishes.
func (d *ChunkDecoder) Push(frame map[string]any) (map[string]any, error) {
	if frameType(frame) != "rpc_chunk" {
		if d.chunkID != "" {
			d.reset()
			return nil, errors.New("RPC chunk sequence was interrupted")
		}
		return frame, nil
	}
	decoded, err := d.pushChunk(frame)
	if err != nil {
		d.reset()
		return nil, fmt.Errorf("invalid RPC chunk: %w", err)
	}
	return decoded, nil
}

func (d *ChunkDecoder) reset() {
	d.chunkID = ""
	d.count = 0
	d.byteLength = 0
	d.nextIndex = 0
	d.parts = nil
}

func (d *ChunkDecoder) pushChunk(frame map[string]any) (map[string]any, error) {
	header, err := parseChunkHeader(frame)
	if err != nil {
		return nil, err
	}
	if err := d.acceptHeader(header); err != nil {
		return nil, err
	}
	piece, err := base64.StdEncoding.DecodeString(header.data)
	if err != nil {
		return nil, errors.New("chunk data is not valid base64")
	}
	d.parts = append(d.parts, piece)
	d.nextIndex++
	if d.nextIndex < d.count {
		return nil, nil
	}
	return d.finish()
}

func parseChunkHeader(frame map[string]any) (chunkHeader, error) {
	chunkID, err := chunkIDField(frame)
	if err != nil {
		return chunkHeader{}, err
	}
	index, count, byteLength, err := chunkDimensions(frame)
	if err != nil {
		return chunkHeader{}, err
	}
	data, err := chunkDataField(frame, count, byteLength)
	if err != nil {
		return chunkHeader{}, err
	}
	return chunkHeader{
		chunkID:    chunkID,
		index:      index,
		count:      count,
		byteLength: byteLength,
		data:       data,
	}, nil
}

func chunkIDField(frame map[string]any) (string, error) {
	chunkID, ok := frame["chunkId"].(string)
	if !ok || chunkID == "" || len(chunkID) > 128 {
		return "", errors.New("invalid chunkId")
	}
	return chunkID, nil
}

func chunkDimensions(frame map[string]any) (int, int, int, error) {
	index, okIndex := intField(frame, "index")
	count, okCount := intField(frame, "count")
	byteLength, okLength := intField(frame, "byteLength")
	if !okIndex || !okCount || !okLength {
		return 0, 0, 0, errors.New("chunk indices and lengths must be integers")
	}
	if count <= 0 || byteLength <= 0 || byteLength > maxReassembledBytes {
		return 0, 0, 0, errors.New("chunk byteLength or count is out of range")
	}
	return index, count, byteLength, nil
}

func chunkDataField(frame map[string]any, count int, byteLength int) (string, error) {
	data, ok := frame["data"].(string)
	if !ok || data == "" || count <= 0 || byteLength <= 0 {
		return "", errors.New("invalid chunk metadata")
	}
	return data, nil
}

func (d *ChunkDecoder) acceptHeader(header chunkHeader) error {
	if d.chunkID == "" {
		if header.index != 0 {
			return errors.New("chunk run does not start at index 0")
		}
		d.chunkID = header.chunkID
		d.count = header.count
		d.byteLength = header.byteLength
		return nil
	}
	if header.chunkID != d.chunkID || header.index != d.nextIndex || header.count != d.count || header.byteLength != d.byteLength {
		return errors.New("chunk run is out of order")
	}
	return nil
}

func (d *ChunkDecoder) finish() (map[string]any, error) {
	payload := make([]byte, 0, d.byteLength)
	for _, part := range d.parts {
		payload = append(payload, part...)
	}
	if len(payload) != d.byteLength {
		return nil, errors.New("reassembled length does not match byteLength")
	}
	d.reset()
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, fmt.Errorf("reassembled payload is not a JSON object: %w", err)
	}
	if decoded == nil {
		return nil, errors.New("reassembled content is not a JSON object")
	}
	return decoded, nil
}

func frameType(frame map[string]any) string {
	value, ok := frame["type"].(string)
	if !ok {
		return ""
	}
	return value
}

func intField(frame map[string]any, key string) (int, bool) {
	switch value := frame[key].(type) {
	case float64:
		if value != float64(int(value)) {
			return 0, false
		}
		return int(value), true
	case json.Number:
		number, err := value.Int64()
		return int(number), err == nil
	case int:
		return value, true
	default:
		return 0, false
	}
}
