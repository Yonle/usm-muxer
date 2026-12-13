package usm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	decryptVideoMinSize = 0x240
	decryptAudioMinSize = 0x141
	decryptVideoPrefix  = 0x40
	decryptVideoMiddle  = 0x100
	decryptVideoTail    = 0x140
	decryptAudioPrefix  = 0x140
	decryptIOBufferSize = 64 * 1024
	maxAudioHeaderSize  = 16 * 1024 * 1024
)

// DecryptFile decrypts the supported CRI USM packet encryption in inputPath
// and writes the result to outputPath. Chunk headers, metadata, section markers,
// padding, and non-media chunks are copied unchanged.
//
// Video (@SFV and @ALP) and ADX audio (@SFA) use separate keys derived from key.
// HCA audio is detected through AUDIO_HDRINFO and left untouched, matching
// usmbreak's handling of HCA's separate encryption scheme.
//
// The output is written to a temporary file in the destination directory and
// renamed into place only after the complete input has been processed.
func DecryptFile(inputPath, outputPath string, key uint64) error {
	if inputPath == "" {
		return errors.New("empty input path")
	}
	if outputPath == "" {
		return errors.New("empty output path")
	}

	input, err := os.Open(inputPath)
	if err != nil {
		return fmt.Errorf("open input USM: %w", err)
	}
	inputInfo, err := input.Stat()
	if err != nil {
		_ = input.Close()
		return fmt.Errorf("stat input USM: %w", err)
	}
	if !inputInfo.Mode().IsRegular() {
		_ = input.Close()
		return fmt.Errorf("input USM is not a regular file")
	}

	outputDir := filepath.Dir(outputPath)
	if outputDir == "" {
		outputDir = "."
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		_ = input.Close()
		return fmt.Errorf("create output directory: %w", err)
	}

	tmp, err := os.CreateTemp(outputDir, ".usmdec-*.tmp")
	if err != nil {
		_ = input.Close()
		return fmt.Errorf("create temporary output: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	keys := deriveEncryptionKeys(key)
	if err := decryptUSMChunks(tmp, input, inputInfo.Size(), keys); err != nil {
		_ = tmp.Close()
		_ = input.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = input.Close()
		return fmt.Errorf("sync decrypted output: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = input.Close()
		return fmt.Errorf("close decrypted output: %w", err)
	}
	if err := input.Close(); err != nil {
		return fmt.Errorf("close input USM: %w", err)
	}
	if err := os.Rename(tmpName, outputPath); err != nil {
		return fmt.Errorf("install decrypted output: %w", err)
	}
	return nil
}

func decryptUSMChunks(dst io.Writer, src *os.File, fileSize int64, keys encryptionKeys) error {
	var packetHeader [16]byte
	var offset int64
	isHCA := false

	for offset < fileSize {
		remaining := fileSize - offset
		if remaining < int64(len(packetHeader)) {
			return fmt.Errorf("truncated USM chunk header at offset 0x%x: %d bytes remain", offset, remaining)
		}
		if err := readAtFull(src, packetHeader[:], offset); err != nil {
			return fmt.Errorf("read USM chunk header at offset 0x%x: %w", offset, err)
		}

		chunkID := string(packetHeader[:4])
		declaredSize := int64(binary.BigEndian.Uint32(packetHeader[4:8]))
		payloadOffset := int64(packetHeader[9])
		paddingSize := int64(binary.BigEndian.Uint16(packetHeader[10:12]))
		payloadType := packetHeader[15]

		if declaredSize < 8 {
			return fmt.Errorf("invalid %s chunk size %d at offset 0x%x", chunkID, declaredSize, offset)
		}
		chunkSize := declaredSize + 8
		if chunkSize > remaining {
			return fmt.Errorf("truncated %s chunk at offset 0x%x: declares %d bytes, only %d remain", chunkID, offset, chunkSize, remaining)
		}

		if err := writeFull(dst, packetHeader[:]); err != nil {
			return fmt.Errorf("write %s header at offset 0x%x: %w", chunkID, offset, err)
		}

		mediaChunk := chunkID == "@SFV" || chunkID == "@SFA" || chunkID == "@ALP"
		streamOrHeader := payloadType == 0 || payloadType == 1
		if !mediaChunk || !streamOrHeader {
			if err := copyFileRange(dst, src, offset+16, chunkSize-16); err != nil {
				return fmt.Errorf("copy %s chunk at offset 0x%x: %w", chunkID, offset, err)
			}
			offset += chunkSize
			continue
		}

		if payloadOffset < 8 {
			return fmt.Errorf("invalid %s payload offset %d at offset 0x%x", chunkID, payloadOffset, offset)
		}
		if declaredSize < payloadOffset || declaredSize-payloadOffset < paddingSize {
			return fmt.Errorf("invalid %s payload/padding sizes at offset 0x%x: declared=%d payload_offset=%d padding=%d", chunkID, offset, declaredSize, payloadOffset, paddingSize)
		}

		headerRemainder := payloadOffset - 8
		payloadSize := declaredSize - payloadOffset - paddingSize
		payloadStart := offset + 8 + payloadOffset
		if headerRemainder+payloadSize+paddingSize != chunkSize-16 {
			return fmt.Errorf("internal %s chunk layout mismatch at offset 0x%x", chunkID, offset)
		}
		if err := copyFileRange(dst, src, offset+16, headerRemainder); err != nil {
			return fmt.Errorf("copy %s chunk header extension at offset 0x%x: %w", chunkID, offset, err)
		}

		switch {
		case chunkID == "@SFA" && payloadType == 1:
			// usmbreak inspects AUDIO_HDRINFO to identify HCA. The audio header
			// itself is never transformed.
			if payloadSize > maxAudioHeaderSize {
				return fmt.Errorf("AUDIO_HDRINFO payload is unreasonably large: %d bytes", payloadSize)
			}
			headerPayload, err := readFileRange(src, payloadStart, payloadSize)
			if err != nil {
				return fmt.Errorf("read AUDIO_HDRINFO payload: %w", err)
			}
			detectedHCA, isAudioHeader, err := detectHCAAudioHeader(headerPayload)
			if err != nil {
				return fmt.Errorf("inspect AUDIO_HDRINFO at offset 0x%x: %w", offset, err)
			}
			if isAudioHeader {
				isHCA = detectedHCA
			}
			if err := writeFull(dst, headerPayload); err != nil {
				return fmt.Errorf("write AUDIO_HDRINFO payload: %w", err)
			}

		case (chunkID == "@SFV" || chunkID == "@ALP") && payloadSize >= decryptVideoMinSize:
			if err := writeDecryptedVideoPayload(dst, src, payloadStart, payloadSize, keys.video); err != nil {
				return fmt.Errorf("decrypt %s payload at offset 0x%x: %w", chunkID, offset, err)
			}

		case chunkID == "@SFA" && payloadType == 0 && !isHCA && payloadSize >= decryptAudioMinSize:
			if err := writeDecryptedAudioPayload(dst, src, payloadStart, payloadSize, keys.audio); err != nil {
				return fmt.Errorf("decrypt ADX payload at offset 0x%x: %w", offset, err)
			}

		default:
			if err := copyFileRange(dst, src, payloadStart, payloadSize); err != nil {
				return fmt.Errorf("copy %s payload at offset 0x%x: %w", chunkID, offset, err)
			}
		}

		if paddingSize > 0 {
			paddingStart := payloadStart + payloadSize
			if err := copyFileRange(dst, src, paddingStart, paddingSize); err != nil {
				return fmt.Errorf("copy %s padding at offset 0x%x: %w", chunkID, offset, err)
			}
		}
		offset += chunkSize
	}

	return nil
}

func writeDecryptedVideoPayload(dst io.Writer, src io.ReaderAt, payloadOffset, payloadSize int64, videoKey [videoKeySize]byte) error {
	if payloadSize < 0 {
		return fmt.Errorf("negative video payload size %d", payloadSize)
	}
	if payloadSize < decryptVideoMinSize {
		return copyReaderAtRange(dst, src, payloadOffset, payloadSize)
	}

	// usmbreak decrypts the packet tail first because the first 0x100 bytes
	// of that tail are needed to decrypt the earlier 0x100-byte middle block.
	// Do the first pass without writing, retaining only that lookahead.
	var lookahead [decryptVideoMiddle]byte
	rolling := videoKey
	var buf [decryptIOBufferSize]byte
	remaining := payloadSize - decryptVideoTail
	position := int64(0)
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if err := readAtFull(src, buf[:int(n)], payloadOffset+decryptVideoTail+position); err != nil {
			return fmt.Errorf("read encrypted video tail: %w", err)
		}
		for i := 0; i < int(n); i++ {
			loopIndex := int64(0x100) + position + int64(i)
			keyIndex := 0x20 + int(loopIndex%0x20)
			plain := buf[i] ^ rolling[keyIndex]
			rolling[keyIndex] = plain ^ videoKey[keyIndex]
			if loopIndex < 0x200 {
				lookahead[loopIndex-0x100] = plain
			}
		}
		position += n
		remaining -= n
	}

	// Bytes 0x00..0x3f are not encrypted.
	if err := copyReaderAtRange(dst, src, payloadOffset, decryptVideoPrefix); err != nil {
		return fmt.Errorf("copy video clear prefix: %w", err)
	}

	// Decrypt packet offsets 0x40..0x13f using the rolling state left by
	// the tail pass, mixed with the now-decrypted lookahead bytes.
	var middle [decryptVideoMiddle]byte
	if err := readAtFull(src, middle[:], payloadOffset+decryptVideoPrefix); err != nil {
		return fmt.Errorf("read encrypted video middle: %w", err)
	}
	for i := range middle {
		keyIndex := i % 0x20
		rolling[keyIndex] ^= lookahead[i]
		middle[i] ^= rolling[keyIndex]
	}
	if err := writeFull(dst, middle[:]); err != nil {
		return fmt.Errorf("write decrypted video middle: %w", err)
	}

	// Emit the decrypted tail in a second pass, starting with a fresh key as
	// the reference implementation does for each packet.
	rolling = videoKey
	remaining = payloadSize - decryptVideoTail
	position = 0
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if err := readAtFull(src, buf[:int(n)], payloadOffset+decryptVideoTail+position); err != nil {
			return fmt.Errorf("read encrypted video tail: %w", err)
		}
		for i := 0; i < int(n); i++ {
			loopIndex := int64(0x100) + position + int64(i)
			keyIndex := 0x20 + int(loopIndex%0x20)
			buf[i] ^= rolling[keyIndex]
			rolling[keyIndex] = buf[i] ^ videoKey[keyIndex]
		}
		if err := writeFull(dst, buf[:int(n)]); err != nil {
			return fmt.Errorf("write decrypted video tail: %w", err)
		}
		position += n
		remaining -= n
	}
	return nil
}

func writeDecryptedAudioPayload(dst io.Writer, src io.ReaderAt, payloadOffset, payloadSize int64, audioKey [audioKeySize]byte) error {
	if payloadSize < 0 {
		return fmt.Errorf("negative audio payload size %d", payloadSize)
	}
	if payloadSize < decryptAudioMinSize {
		return copyReaderAtRange(dst, src, payloadOffset, payloadSize)
	}
	if err := copyReaderAtRange(dst, src, payloadOffset, decryptAudioPrefix); err != nil {
		return fmt.Errorf("copy audio clear prefix: %w", err)
	}

	var buf [decryptIOBufferSize]byte
	remaining := payloadSize - decryptAudioPrefix
	position := int64(decryptAudioPrefix)
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if err := readAtFull(src, buf[:int(n)], payloadOffset+position); err != nil {
			return fmt.Errorf("read encrypted audio payload: %w", err)
		}
		for i := 0; i < int(n); i++ {
			buf[i] ^= audioKey[int(position%audioKeySize)]
			position++
		}
		if err := writeFull(dst, buf[:int(n)]); err != nil {
			return fmt.Errorf("write decrypted audio payload: %w", err)
		}
		remaining -= n
	}
	return nil
}

func detectHCAAudioHeader(payload []byte) (hca, audioHeader bool, err error) {
	if len(payload) < 4 || string(payload[:4]) != "@UTF" {
		return false, false, fmt.Errorf("AUDIO_HDRINFO payload does not begin with @UTF")
	}
	if len(payload) < 32 {
		return false, false, fmt.Errorf("@UTF table is shorter than its fixed header")
	}

	declaredPayloadSize := uint64(binary.BigEndian.Uint32(payload[4:8]))
	utfSize := declaredPayloadSize + 8
	if utfSize > uint64(len(payload)) {
		return false, false, fmt.Errorf("@UTF declares %d bytes but only %d are available", utfSize, len(payload))
	}
	payload = payload[:int(utfSize)]

	uniqueOffset := uint64(binary.BigEndian.Uint32(payload[8:12]))
	stringsOffset := uint64(binary.BigEndian.Uint32(payload[12:16]))
	byteArrayOffset := uint64(binary.BigEndian.Uint32(payload[16:20]))
	pageNameOffset := uint64(binary.BigEndian.Uint32(payload[20:24]))
	columnCount := uint64(binary.BigEndian.Uint16(payload[24:26]))
	rowSize := uint64(binary.BigEndian.Uint16(payload[26:28]))
	rowCount := uint64(binary.BigEndian.Uint32(payload[28:32]))

	if uniqueOffset > declaredPayloadSize || stringsOffset > byteArrayOffset || byteArrayOffset > declaredPayloadSize {
		return false, false, fmt.Errorf("invalid @UTF array offsets")
	}
	uniqueStart := uint64(8) + uniqueOffset
	stringsStart := uint64(8) + stringsOffset
	stringsEnd := uint64(8) + byteArrayOffset
	if uniqueStart < 32 || uniqueStart > uint64(len(payload)) || stringsStart > stringsEnd || stringsEnd > uint64(len(payload)) {
		return false, false, fmt.Errorf("@UTF offsets exceed table bounds")
	}
	if columnCount > (uniqueStart-32)/5 {
		return false, false, fmt.Errorf("@UTF column descriptors exceed their table region")
	}
	stringsData := payload[stringsStart:stringsEnd]
	pageName, ok := utfCString(stringsData, pageNameOffset)
	if !ok {
		return false, false, fmt.Errorf("invalid @UTF page-name string offset")
	}
	if pageName != "AUDIO_HDRINFO" {
		return false, false, nil
	}
	if rowCount > 1 {
		return false, false, fmt.Errorf("AUDIO_HDRINFO table has %d rows; expected at most one", rowCount)
	}
	if rowCount == 0 {
		return false, true, nil
	}

	rowDataEnd := uniqueStart + rowSize*rowCount
	if rowDataEnd > stringsStart {
		return false, false, fmt.Errorf("@UTF row data overlaps the string array")
	}
	row := payload[uniqueStart:rowDataEnd]
	var rowOffset uint64
	for i := uint64(0); i < columnCount; i++ {
		descriptorOffset := uint64(32) + i*5
		descriptor := payload[descriptorOffset]
		nameOffset := uint64(binary.BigEndian.Uint32(payload[descriptorOffset+1 : descriptorOffset+5]))
		name, ok := utfCString(stringsData, nameOffset)
		if !ok {
			return false, false, fmt.Errorf("invalid @UTF column-name string offset")
		}

		elementType := descriptor & 0x1f
		recurrence := descriptor >> 5
		if recurrence == 1 {
			// Match usmbreak: recurring/shared columns are not inspected.
			continue
		}
		if recurrence != 2 {
			return false, false, fmt.Errorf("invalid @UTF column recurrence %d", recurrence)
		}

		elementSize, ok := utfElementSize(elementType)
		if !ok {
			return false, false, fmt.Errorf("unknown @UTF element type 0x%x", elementType)
		}
		if rowOffset+elementSize > uint64(len(row)) {
			return false, false, fmt.Errorf("@UTF row data is shorter than its column schema")
		}

		if name == "audio_codec" {
			if elementType != utfI8 {
				return false, false, fmt.Errorf("AUDIO_HDRINFO audio_codec is not I8")
			}
			return row[rowOffset] == 4, true, nil
		}
		rowOffset += elementSize
	}
	return false, true, nil
}

func utfElementSize(elementType byte) (uint64, bool) {
	switch elementType {
	case utfI8, utfU8:
		return 1, true
	case utfI16, utfU16:
		return 2, true
	case utfI32, utfU32, utfF32, utfString:
		return 4, true
	case utfI64, utfU64, utfBytes:
		return 8, true
	default:
		return 0, false
	}
}

func utfCString(data []byte, offset uint64) (string, bool) {
	if offset >= uint64(len(data)) {
		return "", false
	}
	for i := int(offset); i < len(data); i++ {
		if data[i] == 0 {
			return string(data[offset:uint64(i)]), true
		}
	}
	return "", false
}

func readAtFull(src io.ReaderAt, dst []byte, offset int64) error {
	if offset < 0 {
		return fmt.Errorf("negative read offset %d", offset)
	}
	n, err := src.ReadAt(dst, offset)
	if n == len(dst) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}

func copyReaderAtRange(dst io.Writer, src io.ReaderAt, offset, size int64) error {
	if size < 0 {
		return fmt.Errorf("negative copy size %d", size)
	}
	if size == 0 {
		return nil
	}
	section := io.NewSectionReader(src, offset, size)
	if _, err := io.CopyN(dst, section, size); err != nil {
		return err
	}
	return nil
}

func copyFileRange(dst io.Writer, src io.ReaderAt, offset, size int64) error {
	return copyReaderAtRange(dst, src, offset, size)
}

func readFileRange(src io.ReaderAt, offset, size int64) ([]byte, error) {
	if size < 0 || size > int64(maxAudioHeaderSize) {
		return nil, fmt.Errorf("invalid metadata payload size %d", size)
	}
	data := make([]byte, int(size))
	if err := readAtFull(src, data, offset); err != nil {
		return nil, err
	}
	return data, nil
}
