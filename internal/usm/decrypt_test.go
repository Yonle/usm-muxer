package usm

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestDecryptFileRoundTripVideoAndADX(t *testing.T) {
	const key uint64 = 0x123456789ABCDEF0
	keys := deriveEncryptionKeys(key)

	videoPayload := makeDeterministicPayload(0x240+128*1024+37, 11)
	audioPayload := makeDeterministicPayload(0x141+64*1024+19, 29)

	videoChunk, err := makeStreamChunk("@SFV", 0, 0, 0, 3000, videoPayload)
	if err != nil {
		t.Fatal(err)
	}
	videoEncrypted := append([]byte(nil), videoChunk...)
	if err := encryptChunkPayloadInPlace(videoEncrypted, keys); err != nil {
		t.Fatal(err)
	}

	audioHeader := makeAudioHeaderFixture(t, 2)
	audioHeaderChunk, err := makeChunk("@SFA", 0, 1, 0, usmClock, audioHeader, 8)
	if err != nil {
		t.Fatal(err)
	}
	audioChunk, err := makeStreamChunk("@SFA", 0, 0, 0, usmClock, audioPayload)
	if err != nil {
		t.Fatal(err)
	}
	audioEncrypted := append([]byte(nil), audioChunk...)
	if err := encryptChunkPayloadInPlace(audioEncrypted, keys); err != nil {
		t.Fatal(err)
	}

	metadataChunk, err := makeChunk("@SFV", 0, 3, 0, 3000, []byte("metadata must remain untouched"), 0)
	if err != nil {
		t.Fatal(err)
	}
	sectionEnd, err := makeSectionEnd("@SFA", 0, usmClock, "#CONTENTS END   ===============")
	if err != nil {
		t.Fatal(err)
	}
	cridChunk, err := makeChunk("CRID", 0, 1, 0, 0, []byte("directory bytes"), 0)
	if err != nil {
		t.Fatal(err)
	}

	plain := bytes.Join([][]byte{cridChunk, metadataChunk, videoChunk, audioHeaderChunk, audioChunk, sectionEnd}, nil)
	encrypted := bytes.Join([][]byte{cridChunk, metadataChunk, videoEncrypted, audioHeaderChunk, audioEncrypted, sectionEnd}, nil)

	dir := t.TempDir()
	inputPath := filepath.Join(dir, "encrypted.usm")
	outputPath := filepath.Join(dir, "decrypted.usm")
	if err := os.WriteFile(inputPath, encrypted, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := DecryptFile(inputPath, outputPath, key); err != nil {
		t.Fatalf("DecryptFile: %v", err)
	}
	got, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		for i := range plain {
			if got[i] != plain[i] {
				t.Fatalf("decrypted USM differs at 0x%x: got %02x want %02x", i, got[i], plain[i])
			}
		}
		t.Fatalf("decrypted USM differs: got %d bytes, want %d", len(got), len(plain))
	}
}

func TestDecryptFileLeavesHCAAudioUntouched(t *testing.T) {
	const key uint64 = 0x123456789ABCDEF0
	keys := deriveEncryptionKeys(key)

	videoPayload := makeDeterministicPayload(0x300, 7)
	videoChunk, err := makeStreamChunk("@SFV", 0, 0, 0, 3000, videoPayload)
	if err != nil {
		t.Fatal(err)
	}
	videoEncrypted := append([]byte(nil), videoChunk...)
	if err := encryptChunkPayloadInPlace(videoEncrypted, keys); err != nil {
		t.Fatal(err)
	}

	hcaHeader := makeAudioHeaderFixture(t, 4)
	hcaHeaderChunk, err := makeChunk("@SFA", 0, 1, 0, usmClock, hcaHeader, 8)
	if err != nil {
		t.Fatal(err)
	}
	// usmbreak deliberately does not transform HCA packets. Keep this payload
	// unencrypted even though it exceeds the ADX encryption threshold.
	hcaPayload := makeDeterministicPayload(0x220, 43)
	hcaChunk, err := makeStreamChunk("@SFA", 0, 0, 0, usmClock, hcaPayload)
	if err != nil {
		t.Fatal(err)
	}

	plain := bytes.Join([][]byte{videoChunk, hcaHeaderChunk, hcaChunk}, nil)
	input := bytes.Join([][]byte{videoEncrypted, hcaHeaderChunk, hcaChunk}, nil)
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "hca.usm")
	outputPath := filepath.Join(dir, "hca-dec.usm")
	if err := os.WriteFile(inputPath, input, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DecryptFile(inputPath, outputPath, key); err != nil {
		t.Fatalf("DecryptFile: %v", err)
	}
	got, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		for i := range plain {
			if got[i] != plain[i] {
				t.Fatalf("HCA USM differs at 0x%x: got %02x want %02x", i, got[i], plain[i])
			}
		}
		t.Fatal("HCA USM changed during decryption; HCA audio should be left untouched")
	}
}

func TestDecryptFileRejectsTruncatedChunkWithoutInstallingOutput(t *testing.T) {
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "truncated.usm")
	outputPath := filepath.Join(dir, "out.usm")
	// A packet header whose declared body extends beyond EOF.
	data := make([]byte, 16)
	copy(data[:4], "@SFV")
	data[4] = 0x01
	data[5] = 0x00
	data[6] = 0x00
	data[7] = 0x00
	data[9] = payloadOffset
	if err := os.WriteFile(inputPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, []byte("previous output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DecryptFile(inputPath, outputPath, 1); err == nil {
		t.Fatal("expected truncated chunk error")
	}
	got, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "previous output" {
		t.Fatalf("failed decryption replaced existing output: %q", got)
	}
}

func TestDetectHCAAudioHeader(t *testing.T) {
	for _, tc := range []struct {
		codec int8
		want  bool
	}{
		{codec: 2, want: false},
		{codec: 4, want: true},
	} {
		payload := makeAudioHeaderFixture(t, tc.codec)
		got, found, err := detectHCAAudioHeader(payload)
		if err != nil {
			t.Fatalf("codec %d: %v", tc.codec, err)
		}
		if !found {
			t.Fatalf("codec %d: AUDIO_HDRINFO was not recognized", tc.codec)
		}
		if got != tc.want {
			t.Fatalf("codec %d: HCA = %v, want %v", tc.codec, got, tc.want)
		}
	}
}

func makeAudioHeaderFixture(t *testing.T, codec int8) []byte {
	t.Helper()
	payload, err := packUTF([]utfPage{
		page("AUDIO_HDRINFO",
			i8("audio_codec", codec),
			i32("sampling_rate", 48000),
			i32("total_samples", 96000),
			i8("num_channels", 2),
		),
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func makeDeterministicPayload(size int, seed byte) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*37 + int(seed))
	}
	return payload
}

func TestWriteDecryptedVideoPayloadMatchesUsmBreakTransform(t *testing.T) {
	keys := deriveEncryptionKeys(0x123456789ABCDEF0)
	for _, size := range []int{decryptVideoMinSize - 1, decryptVideoMinSize, decryptVideoMinSize + 1, 0x240 + 0x10000 + 31} {
		plain := makeDeterministicPayload(size, byte(size))
		encrypted := append([]byte(nil), plain...)
		encryptVideoPayloadInPlace(encrypted, keys.video)

		want := append([]byte(nil), encrypted...)
		decryptVideoPacketReference(want, keys.video)

		var got bytes.Buffer
		if err := writeDecryptedVideoPayload(&got, bytes.NewReader(encrypted), 0, int64(len(encrypted)), keys.video); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("size %d: streamed decryption differs from usmbreak reference", size)
		}
		if !bytes.Equal(got.Bytes(), plain) {
			t.Fatalf("size %d: reference transform did not restore plaintext", size)
		}
	}
}

func TestWriteDecryptedAudioPayloadMatchesUsmBreakTransform(t *testing.T) {
	keys := deriveEncryptionKeys(0x123456789ABCDEF0)
	for _, size := range []int{decryptAudioMinSize - 1, decryptAudioMinSize, decryptAudioMinSize + 1, 0x140 + 64*1024 + 13} {
		plain := makeDeterministicPayload(size, byte(size>>1))
		encrypted := append([]byte(nil), plain...)
		encryptAudioPayloadInPlace(encrypted, keys.audio)

		var got bytes.Buffer
		if err := writeDecryptedAudioPayload(&got, bytes.NewReader(encrypted), 0, int64(len(encrypted)), keys.audio); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(got.Bytes(), plain) {
			t.Fatalf("size %d: streamed audio decryption did not restore plaintext", size)
		}
	}
}

func decryptVideoPacketReference(packet []byte, videoKey [videoKeySize]byte) {
	if len(packet) < videoEncryptMinSize {
		return
	}
	rolling := videoKey
	packetLength := len(packet)
	encryptedPartSize := packetLength - 0x40
	for i := 0x100; i < encryptedPartSize; i++ {
		packetIndex := 0x40 + i
		keyIndex := 0x20 + i%0x20
		packet[packetIndex] ^= rolling[keyIndex]
		rolling[keyIndex] = packet[packetIndex] ^ videoKey[keyIndex]
	}
	for i := 0; i < 0x100; i++ {
		keyIndex := i % 0x20
		rolling[keyIndex] ^= packet[0x140+i]
		packet[0x40+i] ^= rolling[keyIndex]
	}
}
