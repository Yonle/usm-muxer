package usm

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
)

func makeChunkHeader(id string, channel, payloadType byte, frameTime, frameRate uint32, payloadSize, padding int64) ([]byte, error) {
	if len(id) != 4 {
		return nil, fmt.Errorf("chunk ID must be four bytes, got %q", id)
	}
	if padding < 0 || padding > math.MaxUint16 {
		return nil, fmt.Errorf("invalid chunk padding %d", padding)
	}
	if payloadSize < 0 {
		return nil, fmt.Errorf("invalid chunk payload size %d", payloadSize)
	}
	maxPayload := int64(math.MaxUint32) - int64(payloadOffset) - padding
	if payloadSize > maxPayload {
		return nil, fmt.Errorf("chunk %s exceeds 32-bit size", id)
	}
	chunkSize := int64(payloadOffset) + payloadSize + padding

	out := make([]byte, 0, chunkHeaderSize)
	out = append(out, id...)
	out = binary.BigEndian.AppendUint32(out, uint32(chunkSize))
	out = append(out, 0, payloadOffset)
	out = binary.BigEndian.AppendUint16(out, uint16(padding))
	out = append(out, channel, 0, 0, payloadType)
	out = binary.BigEndian.AppendUint32(out, frameTime)
	out = binary.BigEndian.AppendUint32(out, frameRate)
	out = append(out, make([]byte, 8)...)
	return out, nil
}

func makeChunk(id string, channel, payloadType byte, frameTime, frameRate uint32, payload []byte, padding int) ([]byte, error) {
	header, err := makeChunkHeader(id, channel, payloadType, frameTime, frameRate, int64(len(payload)), int64(padding))
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(header)+len(payload)+padding)
	out = append(out, header...)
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

func alignedPadding64(payloadSize int64, alignment int64) int64 {
	n := (int64(chunkHeaderSize) + payloadSize) % alignment
	if n == 0 {
		return 0
	}
	return alignment - n
}

func streamChunkSize(payloadSize int64) (int64, error) {
	if payloadSize < 0 || payloadSize > int64(math.MaxUint32)-int64(payloadOffset)-0x1f {
		return 0, fmt.Errorf("stream chunk payload is too large: %d bytes", payloadSize)
	}
	padding := alignedPadding64(payloadSize, 0x20)
	return int64(chunkHeaderSize) + payloadSize + padding, nil
}

// writeFileChunk writes a file-backed media packet without materializing the
// packet or its padded USM chunk in memory. io.CopyN uses a bounded copy buffer.
func writeFileChunk(w io.Writer, id string, channel, payloadType byte, frameTime, frameRate uint32, src *os.File, offset, payloadSize int64) error {
	return writeFileChunkWithEncryption(w, id, channel, payloadType, frameTime, frameRate, src, offset, payloadSize, nil)
}

func writeFileChunkWithEncryption(w io.Writer, id string, channel, payloadType byte, frameTime, frameRate uint32, src *os.File, offset, payloadSize int64, keys *encryptionKeys) error {
	if src == nil {
		return fmt.Errorf("nil source file for %s chunk", id)
	}
	if offset < 0 || payloadSize < 0 {
		return fmt.Errorf("invalid source range for %s chunk: offset=%d size=%d", id, offset, payloadSize)
	}
	padding := alignedPadding64(payloadSize, 0x20)
	header, err := makeChunkHeader(id, channel, payloadType, frameTime, frameRate, payloadSize, padding)
	if err != nil {
		return err
	}
	if err := writeFull(w, header); err != nil {
		return fmt.Errorf("write %s header: %w", id, err)
	}
	section := io.NewSectionReader(src, offset, payloadSize)
	var copyErr error
	if keys != nil && (payloadType == 0 || payloadType == 1) && !(id == "@SFA" && payloadType == 1) {
		switch id {
		case "@SFV", "@ALP":
			copyErr = writeEncryptedVideoPayload(w, section, payloadSize, keys.video)
		case "@SFA":
			copyErr = writeEncryptedAudioPayload(w, section, payloadSize, keys.audio)
		default:
			_, copyErr = io.CopyN(w, section, payloadSize)
		}
	} else {
		_, copyErr = io.CopyN(w, section, payloadSize)
	}
	if copyErr != nil {
		return fmt.Errorf("copy %s payload at offset %d (%d bytes): %w", id, offset, payloadSize, copyErr)
	}
	if padding > 0 {
		var zeros [0x20]byte
		if err := writeFull(w, zeros[:padding]); err != nil {
			return fmt.Errorf("write %s padding: %w", id, err)
		}
	}
	return nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func makeStreamChunk(id string, channel, payloadType byte, frameTime, frameRate uint32, payload []byte) ([]byte, error) {
	return makeChunk(id, channel, payloadType, frameTime, frameRate, payload, alignedPadding(len(payload), 0x20))
}

func makeSectionEnd(id string, channel byte, frameRate uint32, marker string) ([]byte, error) {
	return makeChunk(id, channel, 2, 0, frameRate, append([]byte(marker), 0), 0)
}
