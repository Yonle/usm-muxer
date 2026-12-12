package usm

import (
	"encoding/binary"
	"fmt"
	"os"
)

type ADX struct {
	Header        []byte
	Frames        []byte
	SampleRate    int
	Channels      int
	TotalSamples  int
	BlockSize     int
	BitsPerSample int
}

func readADX(path string) (*ADX, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ADX: %w", err)
	}
	if len(data) < 20 {
		return nil, fmt.Errorf("ADX is too short: %d bytes", len(data))
	}
	if binary.BigEndian.Uint16(data[0:2]) != 0x8000 {
		return nil, fmt.Errorf("invalid ADX signature: %02x%02x", data[0], data[1])
	}
	headerSize := int(binary.BigEndian.Uint16(data[2:4])) + 4
	if headerSize < 20 || headerSize > len(data) {
		return nil, fmt.Errorf("invalid ADX header size %d (file size %d)", headerSize, len(data))
	}
	encodingType := int(data[4])
	blockSize := int(data[5])
	bitsPerSample := int(data[6])
	channels := int(data[7])
	sampleRate := int(binary.BigEndian.Uint32(data[8:12]))
	totalSamples := int(binary.BigEndian.Uint32(data[12:16]))
	version := data[18]
	flags := data[19]

	if encodingType != adxTypeStandard {
		return nil, fmt.Errorf("unsupported ADX encoding type %d (want standard ADX type 3)", encodingType)
	}
	if blockSize != adxFrameSize || bitsPerSample != 4 {
		return nil, fmt.Errorf("unsupported ADX frame format: block=%d bits=%d (want 18-byte / 4-bit)", blockSize, bitsPerSample)
	}
	if channels < 1 || channels > 2 {
		return nil, fmt.Errorf("unsupported ADX channel count %d (want 1 or 2)", channels)
	}
	if sampleRate <= 0 || totalSamples <= 0 {
		return nil, fmt.Errorf("invalid ADX sample rate or sample count: %d Hz, %d samples", sampleRate, totalSamples)
	}
	// The first cut deliberately accepts only ordinary, unencrypted ADX v3.
	// Other versions/flags need separate handling for encryption and loop metadata.
	if version != 3 || flags != 0 {
		return nil, fmt.Errorf("unsupported ADX version/flags: version=%d flags=0x%02x (want version 3, flags 0)", version, flags)
	}

	frameGroupSize := blockSize * channels
	blocks := (totalSamples + adxBlockSamples - 1) / adxBlockSamples
	needed := blocks * frameGroupSize
	if len(data)-headerSize < needed {
		return nil, fmt.Errorf("ADX payload truncated: need %d bytes for %d samples, have %d", needed, totalSamples, len(data)-headerSize)
	}
	// Ignore any trailing padding/tag bytes after the number of blocks required
	// by the declared sample count. Preserve the original complete ADX header.
	frames := append([]byte(nil), data[headerSize:headerSize+needed]...)
	return &ADX{
		Header:        append([]byte(nil), data[:headerSize]...),
		Frames:        frames,
		SampleRate:    sampleRate,
		Channels:      channels,
		TotalSamples:  totalSamples,
		BlockSize:     blockSize,
		BitsPerSample: bitsPerSample,
	}, nil
}

type audioPacket struct {
	Payload   []byte
	FrameTime uint32
}

func (a *ADX) packets() ([]audioPacket, error) {
	groupSize := a.BlockSize * a.Channels
	blocksTotal := len(a.Frames) / groupSize
	var packets []audioPacket
	blockPos := 0
	samplesBefore := int64(0)
	for blockPos < blocksTotal {
		// Choose block boundaries nearest to exact 1/30-second intervals.
		interval := int64(len(packets) + 1)
		target := int((interval*int64(a.SampleRate) + 480) / 960) // round(interval * rate / (32*30))
		count := target - blockPos
		if count < 1 {
			count = 1
		}
		if blockPos+count > blocksTotal {
			count = blocksTotal - blockPos
		}
		start := blockPos * groupSize
		end := (blockPos + count) * groupSize
		frameTime := uint32((samplesBefore*usmClock + int64(a.SampleRate)/2) / int64(a.SampleRate))
		packets = append(packets, audioPacket{
			Payload:   append([]byte(nil), a.Frames[start:end]...),
			FrameTime: frameTime,
		})
		blockPos += count
		samplesBefore += int64(count * adxBlockSamples)
	}
	return packets, nil
}
