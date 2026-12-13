package usm

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	videoEncryptMinSize = 0x240
	audioEncryptMinSize = 0x141
	videoKeySize        = 0x40
	audioKeySize        = 0x20
	videoLookaheadSize  = 0x240
)

var audioKeyPattern = [...]byte{'U', 'R', 'U', 'C'}

type encryptionKeys struct {
	video [videoKeySize]byte
	audio [audioKeySize]byte
}

// deriveEncryptionKeys implements the shared-key derivation used by usmbreak.
// Only the lower 56 bits participate; the eighth little-endian key byte is
// intentionally ignored.
func deriveEncryptionKeys(cipherKey uint64) encryptionKeys {
	var keyBytes [8]byte
	binary.LittleEndian.PutUint64(keyBytes[:], cipherKey)

	var keys encryptionKeys
	video := &keys.video

	video[0x00] = keyBytes[0]
	video[0x01] = keyBytes[1]
	video[0x02] = keyBytes[2]
	video[0x03] = keyBytes[3] - 0x34
	video[0x04] = keyBytes[4] + 0xF9
	video[0x05] = keyBytes[5] ^ 0x13
	video[0x06] = keyBytes[6] + 0x61
	video[0x07] = video[0x00] ^ 0xFF
	video[0x08] = video[0x01] + video[0x02]
	video[0x09] = video[0x01] - video[0x07]
	video[0x0A] = video[0x02] ^ 0xFF
	video[0x0B] = video[0x01] ^ 0xFF
	video[0x0C] = video[0x0B] + video[0x09]
	video[0x0D] = video[0x08] - video[0x03]
	video[0x0E] = video[0x0D] ^ 0xFF
	video[0x0F] = video[0x0A] - video[0x0B]
	video[0x10] = video[0x08] - video[0x0F]
	video[0x11] = video[0x10] ^ video[0x07]
	video[0x12] = video[0x0F] ^ 0xFF
	video[0x13] = video[0x03] ^ 0x10
	video[0x14] = video[0x04] - 0x32
	video[0x15] = video[0x05] + 0xED
	video[0x16] = video[0x06] ^ 0xF3
	video[0x17] = video[0x13] - video[0x0F]
	video[0x18] = video[0x15] + video[0x07]
	video[0x19] = 0x21 - video[0x13]
	video[0x1A] = video[0x14] ^ video[0x17]
	video[0x1B] = video[0x16] + video[0x16]
	video[0x1C] = video[0x17] + 0x44
	video[0x1D] = video[0x03] + video[0x04]
	video[0x1E] = video[0x05] - video[0x16]
	video[0x1F] = video[0x1D] ^ video[0x13]

	for i := 0; i < audioKeySize; i++ {
		video[0x20+i] = ^video[i]
		if i%2 != 0 {
			keys.audio[i] = audioKeyPattern[(i>>1)%len(audioKeyPattern)]
		} else {
			keys.audio[i] = ^video[i]
		}
	}

	return keys
}

// encryptVideoPayloadInPlace applies the usmbreak video packet transform.
// The rolling state is seeded from the derived video key for each packet.
func encryptVideoPayloadInPlace(payload []byte, videoKey [videoKeySize]byte) {
	if len(payload) < videoEncryptMinSize {
		return
	}

	rolling := videoKey
	encryptedPartSize := len(payload) - 0x40

	for i := 0; i < 0x100; i++ {
		keyIndex := i % 0x20
		rolling[keyIndex] ^= payload[0x140+i]
		payload[0x40+i] ^= rolling[keyIndex]
	}

	for i := 0x100; i < encryptedPartSize; i++ {
		packetIndex := 0x40 + i
		keyIndex := 0x20 + i%0x20
		plain := payload[packetIndex]
		payload[packetIndex] ^= rolling[keyIndex]
		rolling[keyIndex] = plain ^ videoKey[keyIndex]
	}
}

// encryptAudioPayloadInPlace applies the usmbreak ADX-style audio transform.
func encryptAudioPayloadInPlace(payload []byte, audioKey [audioKeySize]byte) {
	if len(payload) < audioEncryptMinSize {
		return
	}
	for i := 0x140; i < len(payload); i++ {
		payload[i] ^= audioKey[i%audioKeySize]
	}
}

// writeEncryptedVideoPayload applies video encryption without buffering a full
// frame. The first 0x240 bytes are needed together because the first 0x100-byte
// transform uses bytes at 0x140..0x23f as lookahead. Remaining bytes are then
// encrypted sequentially with a fixed-size buffer.
func writeEncryptedVideoPayload(dst io.Writer, src io.Reader, payloadSize int64, videoKey [videoKeySize]byte) error {
	if payloadSize < 0 {
		return fmt.Errorf("negative video payload size %d", payloadSize)
	}
	if payloadSize < videoEncryptMinSize {
		if _, err := io.CopyN(dst, src, payloadSize); err != nil {
			return fmt.Errorf("copy unencrypted video payload: %w", err)
		}
		return nil
	}

	var first [videoLookaheadSize]byte
	if _, err := io.ReadFull(src, first[:]); err != nil {
		return fmt.Errorf("read video encryption lookahead: %w", err)
	}

	rolling := videoKey
	for i := 0; i < 0x100; i++ {
		keyIndex := i % 0x20
		rolling[keyIndex] ^= first[0x140+i]
		first[0x40+i] ^= rolling[keyIndex]
	}

	// This is the second usmbreak loop for i=0x100..0x1ff, covering
	// payload offsets 0x140..0x23f.
	for i := 0x100; i < 0x200; i++ {
		packetIndex := 0x40 + i
		keyIndex := 0x20 + i%0x20
		plain := first[packetIndex]
		first[packetIndex] ^= rolling[keyIndex]
		rolling[keyIndex] = plain ^ videoKey[keyIndex]
	}

	if err := writeFull(dst, first[:]); err != nil {
		return fmt.Errorf("write encrypted video prefix: %w", err)
	}

	remaining := payloadSize - int64(len(first))
	loopIndex := int64(0x200)
	var buf [64 * 1024]byte
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if _, err := io.ReadFull(src, buf[:int(n)]); err != nil {
			return fmt.Errorf("read video payload continuation: %w", err)
		}
		for i := 0; i < int(n); i++ {
			keyIndex := 0x20 + int(loopIndex%0x20)
			plain := buf[i]
			buf[i] ^= rolling[keyIndex]
			rolling[keyIndex] = plain ^ videoKey[keyIndex]
			loopIndex++
		}
		if err := writeFull(dst, buf[:int(n)]); err != nil {
			return fmt.Errorf("write encrypted video continuation: %w", err)
		}
		remaining -= n
	}
	return nil
}

// writeEncryptedAudioPayload applies the repeating audio key while preserving
// bounded memory use. The first 0x140 bytes are copied unchanged.
func writeEncryptedAudioPayload(dst io.Writer, src io.Reader, payloadSize int64, audioKey [audioKeySize]byte) error {
	if payloadSize < 0 {
		return fmt.Errorf("negative audio payload size %d", payloadSize)
	}
	if payloadSize < audioEncryptMinSize {
		if _, err := io.CopyN(dst, src, payloadSize); err != nil {
			return fmt.Errorf("copy unencrypted audio payload: %w", err)
		}
		return nil
	}

	const prefixSize = int64(0x140)
	if _, err := io.CopyN(dst, src, prefixSize); err != nil {
		return fmt.Errorf("copy audio encryption prefix: %w", err)
	}

	remaining := payloadSize - prefixSize
	packetOffset := prefixSize
	var buf [64 * 1024]byte
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if _, err := io.ReadFull(src, buf[:int(n)]); err != nil {
			return fmt.Errorf("read audio payload continuation: %w", err)
		}
		for i := 0; i < int(n); i++ {
			buf[i] ^= audioKey[int(packetOffset%audioKeySize)]
			packetOffset++
		}
		if err := writeFull(dst, buf[:int(n)]); err != nil {
			return fmt.Errorf("write encrypted audio continuation: %w", err)
		}
		remaining -= n
	}
	return nil
}

// encryptChunkPayloadInPlace encrypts eligible payloads in an already-built
// USM chunk. Chunk headers, padding, metadata, section markers, and CRID remain
// unchanged. The current muxer only emits ADX audio, so the HCA exception does
// not apply.
func encryptChunkPayloadInPlace(chunk []byte, keys encryptionKeys) error {
	if len(chunk) < chunkHeaderSize {
		return fmt.Errorf("chunk is too short to inspect for encryption: %d bytes", len(chunk))
	}

	id := string(chunk[:4])
	if id != "@SFV" && id != "@SFA" && id != "@ALP" {
		return nil
	}
	payloadType := chunk[15]
	if payloadType != 0 && payloadType != 1 {
		return nil
	}
	// usmbreak parses AUDIO_HDRINFO but deliberately writes that audio-header
	// payload unchanged. Only @SFA stream-data packets are XOR-encrypted.
	if id == "@SFA" && payloadType == 1 {
		return nil
	}

	declaredSize := int64(binary.BigEndian.Uint32(chunk[4:8]))
	payloadOffset := int64(chunk[9])
	paddingSize := int64(binary.BigEndian.Uint16(chunk[10:12]))
	payloadSize := declaredSize - payloadOffset - paddingSize
	payloadStart := int64(8) + payloadOffset
	if payloadSize < 0 || payloadStart < chunkHeaderSize || payloadStart+payloadSize > int64(len(chunk)) {
		return fmt.Errorf("invalid %s chunk payload bounds: start=%d size=%d chunk=%d", id, payloadStart, payloadSize, len(chunk))
	}

	payload := chunk[int(payloadStart):int(payloadStart+payloadSize)]
	switch id {
	case "@SFV", "@ALP":
		encryptVideoPayloadInPlace(payload, keys.video)
	case "@SFA":
		encryptAudioPayloadInPlace(payload, keys.audio)
	}
	return nil
}
