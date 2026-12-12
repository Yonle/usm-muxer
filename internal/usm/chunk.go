package usm

import (
	"encoding/binary"
	"fmt"
)

func makeChunk(id string, channel, payloadType byte, frameTime, frameRate uint32, payload []byte, padding int) ([]byte, error) {
	if len(id) != 4 {
		return nil, fmt.Errorf("chunk ID must be four bytes, got %q", id)
	}
	if padding < 0 || padding > 0xffff {
		return nil, fmt.Errorf("invalid chunk padding %d", padding)
	}
	chunkSize := payloadOffset + len(payload) + padding
	if uint64(chunkSize) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("chunk %s exceeds 32-bit size", id)
	}
	out := make([]byte, 0, 8+chunkSize)
	out = append(out, id...)
	out = binary.BigEndian.AppendUint32(out, uint32(chunkSize))
	out = append(out, 0, payloadOffset)
	out = binary.BigEndian.AppendUint16(out, uint16(padding))
	out = append(out, channel, 0, 0, payloadType)
	out = binary.BigEndian.AppendUint32(out, frameTime)
	out = binary.BigEndian.AppendUint32(out, frameRate)
	out = append(out, make([]byte, 8)...)
	out = append(out, payload...)
	out = append(out, make([]byte, padding)...)
	return out, nil
}

func alignedPadding(payloadSize, alignment int) int {
	n := (chunkHeaderSize + payloadSize) % alignment
	if n == 0 {
		return 0
	}
	return alignment - n
}

func makeStreamChunk(id string, channel, payloadType byte, frameTime, frameRate uint32, payload []byte) ([]byte, error) {
	return makeChunk(id, channel, payloadType, frameTime, frameRate, payload, alignedPadding(len(payload), 0x20))
}

func makeSectionEnd(id string, channel byte, frameRate uint32, marker string) ([]byte, error) {
	return makeChunk(id, channel, 2, 0, frameRate, append([]byte(marker), 0), 0)
}
