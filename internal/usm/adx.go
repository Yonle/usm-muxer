package usm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
)

// ADX describes an ADX input without loading its compressed audio payload.
// File remains open until Close; Header is retained because it is small and is
// copied into the USM stream as codec extradata.
type ADX struct {
	File          *os.File
	Header        []byte
	EndFrame      []byte
	DataOffset    int64
	DataSize      int64
	SampleRate    int
	Channels      int
	TotalSamples  int
	BlockSize     int
	BitsPerSample int
}

var adxEOFFrame = [...]byte{
	0x80, 0x01, 0x00, 0x0e,
	0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00,
	0x00, 0x00,
}

func readADX(path string) (*ADX, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open ADX: %w", err)
	}
	fail := func(err error) (*ADX, error) {
		_ = f.Close()
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		return fail(fmt.Errorf("stat ADX: %w", err))
	}
	if info.Size() < 20 {
		return fail(fmt.Errorf("ADX is too short: %d bytes", info.Size()))
	}

	var base [20]byte
	if _, err := f.ReadAt(base[:], 0); err != nil {
		return fail(fmt.Errorf("read ADX header: %w", err))
	}
	if binary.BigEndian.Uint16(base[0:2]) != 0x8000 {
		return fail(fmt.Errorf("invalid ADX signature: %02x%02x", base[0], base[1]))
	}
	headerSize := int64(binary.BigEndian.Uint16(base[2:4])) + 4
	if headerSize < 20 || headerSize > info.Size() {
		return fail(fmt.Errorf("invalid ADX header size %d (file size %d)", headerSize, info.Size()))
	}

	encodingType := int(base[4])
	blockSize := int(base[5])
	bitsPerSample := int(base[6])
	channels := int(base[7])
	sampleRate := int(binary.BigEndian.Uint32(base[8:12]))
	totalSamples := int(binary.BigEndian.Uint32(base[12:16]))
	version := base[18]
	flags := base[19]

	if encodingType != adxTypeStandard {
		return fail(fmt.Errorf("unsupported ADX encoding type %d (want standard ADX type 3)", encodingType))
	}
	if blockSize != adxFrameSize || bitsPerSample != 4 {
		return fail(fmt.Errorf("unsupported ADX frame format: block=%d bits=%d (want 18-byte / 4-bit)", blockSize, bitsPerSample))
	}
	if channels < 1 || channels > 2 {
		return fail(fmt.Errorf("unsupported ADX channel count %d (want 1 or 2)", channels))
	}
	if sampleRate <= 0 || totalSamples <= 0 {
		return fail(fmt.Errorf("invalid ADX sample rate or sample count: %d Hz, %d samples", sampleRate, totalSamples))
	}
	// The first cut deliberately accepts only ordinary, unencrypted ADX v3.
	// Other versions/flags need separate handling for encryption and loop metadata.
	if version != 3 || flags != 0 {
		return fail(fmt.Errorf("unsupported ADX version/flags: version=%d flags=0x%02x (want version 3, flags 0)", version, flags))
	}

	blocks := (int64(totalSamples) + adxBlockSamples - 1) / adxBlockSamples
	groupSize := int64(blockSize * channels)
	needed := blocks * groupSize
	available := info.Size() - headerSize
	if available < needed {
		return fail(fmt.Errorf("ADX payload truncated: need %d bytes for %d samples, have %d", needed, totalSamples, available))
	}

	trailing := available - needed

	var endFrame []byte

	switch trailing {
	case 0:
		// Some ADX inputs omit the EOF dummy frame.
		// Generate the standard 18-byte terminator.
		endFrame = append([]byte(nil), adxEOFFrame[:]...)

	case int64(len(adxEOFFrame)):
		var frame [18]byte

		if _, err := f.ReadAt(frame[:], headerSize+needed); err != nil {
			return fail(fmt.Errorf("read ADX EOF frame: %w", err))
		}

		// Verify the EOF marker and its declared length.
		if !bytes.Equal(frame[:4], adxEOFFrame[:4]) {
			return fail(fmt.Errorf(
				"invalid ADX trailing frame: %x",
				frame[:4],
			))
		}

		// Preserve the original bytes.
		endFrame = append([]byte(nil), frame[:]...)

	default:
		return fail(fmt.Errorf(
			"unsupported ADX trailing data: %d bytes after sample payload (want 0 or 18)",
			trailing,
		))
	}

	// The ADX header is at most 65539 bytes due to its 16-bit length field.
	// Retaining it is inexpensive; compressed frames remain on disk.
	header := make([]byte, int(headerSize))
	if _, err := f.ReadAt(header, 0); err != nil {
		return fail(fmt.Errorf("read complete ADX header: %w", err))
	}

	return &ADX{
		File:          f,
		Header:        header,
		EndFrame:      endFrame,
		DataOffset:    headerSize,
		DataSize:      needed,
		SampleRate:    sampleRate,
		Channels:      channels,
		TotalSamples:  totalSamples,
		BlockSize:     blockSize,
		BitsPerSample: bitsPerSample,
	}, nil
}

func (a *ADX) Close() error {
	if a == nil || a.File == nil {
		return nil
	}
	return a.File.Close()
}

type audioPacket struct {
	Offset      int64
	Size        int64
	FrameTime   uint32
	EndOfStream bool
}

// packets returns only packet descriptors. Audio bytes are read from the ADX
// file when the muxer writes each packet, so memory use does not scale with the
// duration or size of the audio track.
func (a *ADX) packets() ([]audioPacket, error) {
	groupSize := int64(a.BlockSize * a.Channels)
	blocksTotal := (int64(a.TotalSamples) + adxBlockSamples - 1) / adxBlockSamples
	var packets []audioPacket
	blockPos := int64(0)
	samplesBefore := int64(0)
	for blockPos < blocksTotal {
		// Choose block boundaries nearest to exact 1/30-second intervals.
		interval := int64(len(packets) + 1)
		target := (interval*int64(a.SampleRate) + 480) / 960 // round(interval * rate / (32*30))
		count := target - blockPos
		if count < 1 {
			count = 1
		}
		if blockPos+count > blocksTotal {
			count = blocksTotal - blockPos
		}
		frameTime := (samplesBefore*usmClock + int64(a.SampleRate)/2) / int64(a.SampleRate)
		if frameTime > int64(^uint32(0)) {
			return nil, fmt.Errorf("ADX duration exceeds USM timestamp range")
		}
		packets = append(packets, audioPacket{
			Offset:    a.DataOffset + blockPos*groupSize,
			Size:      count * groupSize,
			FrameTime: uint32(frameTime),
		})
		blockPos += count
		samplesBefore += count * adxBlockSamples
	}

	if len(a.EndFrame) != len(adxEOFFrame) {
		return nil, fmt.Errorf(
			"invalid ADX EOF frame size: %d",
			len(a.EndFrame),
		)
	}

	endFrameTime := (int64(a.TotalSamples)*usmClock + int64(a.SampleRate)/2) / int64(a.SampleRate)

	if endFrameTime > int64(^uint32(0)) {
		return nil, fmt.Errorf("ADX end timestamp exceeds USM timestamp range")
	}

	packets = append(packets, audioPacket{
		Offset:      a.DataOffset + a.DataSize,
		Size:        int64(len(a.EndFrame)),
		FrameTime:   uint32(endFrameTime),
		EndOfStream: true,
	})
	return packets, nil
}
