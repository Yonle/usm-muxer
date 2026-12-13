package usm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

const testEncryptionKey uint64 = 0x123456789ABCDEF0

func TestDeriveEncryptionKeysUsesLower56Bits(t *testing.T) {
	got := deriveEncryptionKeys(testEncryptionKey)
	wantVideo, _ := hex.DecodeString("f0debc667145950f9acf4321f034cb227877dd763f32665441ab6bcc98d7dfa10f2143998eba6af06530bcde0fcb34dd87882289c0cd99abbe5494336728205e")
	wantAudio, _ := hex.DecodeString("0f5543528e556a436555bc520f55344387552252c0559943be55945267552043")
	if !bytes.Equal(got.video[:], wantVideo) {
		t.Fatalf("video key mismatch:\n got %x\nwant %x", got.video, wantVideo)
	}
	if !bytes.Equal(got.audio[:], wantAudio) {
		t.Fatalf("audio key mismatch:\n got %x\nwant %x", got.audio, wantAudio)
	}

	// usmbreak consumes only the low seven little-endian bytes.
	withoutHighByte := testEncryptionKey & 0x00FFFFFFFFFFFFFF
	if other := deriveEncryptionKeys(withoutHighByte); other != got {
		t.Fatal("key derivation used bits above the lower 56")
	}
}

func TestEncryptVideoPayloadMatchesReferenceVector(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	payload := make([]byte, 0x280+13)
	for i := range payload {
		payload[i] = byte(i*37 + 11)
	}

	encryptVideoPayloadInPlace(payload, keys.video)
	got := fmt.Sprintf("%x", sha256.Sum256(payload))
	const want = "38137045f30c69b47899dc85d7ccc93e78f04fa02d23ca0982cfad57de4c4fdb"
	if got != want {
		t.Fatalf("encrypted video SHA-256 = %s, want %s", got, want)
	}

	for i := 0; i < 0x40; i++ {
		if payload[i] != byte(i*37+11) {
			t.Fatalf("video prefix byte %d was modified", i)
		}
	}
}

func TestEncryptAudioPayloadMatchesReferenceVector(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	payload := make([]byte, 0x180+13)
	for i := range payload {
		payload[i] = byte(i*7 + 3)
	}

	encryptAudioPayloadInPlace(payload, keys.audio)
	got := fmt.Sprintf("%x", sha256.Sum256(payload))
	const want = "a280360c9d34912c881373f15fa120172fb2178cb41b7d772450f64f7af4c120"
	if got != want {
		t.Fatalf("encrypted audio SHA-256 = %s, want %s", got, want)
	}

	for i := 0; i < 0x140; i++ {
		if payload[i] != byte(i*7+3) {
			t.Fatalf("audio prefix byte %d was modified", i)
		}
	}
}

func TestStreamingVideoEncryptionMatchesInMemoryTransform(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	sizes := []int{0, 1, videoEncryptMinSize - 1, videoEncryptMinSize, videoEncryptMinSize + 1, videoEncryptMinSize + 257, 3*64*1024 + 91}
	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			input := make([]byte, size)
			for i := range input {
				input[i] = byte(i*19 + 0x37)
			}
			want := append([]byte(nil), input...)
			encryptVideoPayloadInPlace(want, keys.video)

			var got bytes.Buffer
			if err := writeEncryptedVideoPayload(&got, bytes.NewReader(input), int64(len(input)), keys.video); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("streaming encryption differs: got %d bytes, want %d", got.Len(), len(want))
			}
		})
	}
}

func TestStreamingAudioEncryptionMatchesInMemoryTransform(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	sizes := []int{0, 1, audioEncryptMinSize - 1, audioEncryptMinSize, audioEncryptMinSize + 1, audioEncryptMinSize + 257, 3*64*1024 + 91}
	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			input := make([]byte, size)
			for i := range input {
				input[i] = byte(i*23 + 0x51)
			}
			want := append([]byte(nil), input...)
			encryptAudioPayloadInPlace(want, keys.audio)

			var got bytes.Buffer
			if err := writeEncryptedAudioPayload(&got, bytes.NewReader(input), int64(len(input)), keys.audio); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("streaming encryption differs: got %d bytes, want %d", got.Len(), len(want))
			}
		})
	}
}

func TestEncryptChunkPayloadLeavesHeaderAndPaddingUntouched(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	payload := make([]byte, audioEncryptMinSize+7)
	for i := range payload {
		payload[i] = byte(i*13 + 9)
	}
	chunk, err := makeStreamChunk("@SFA", 0, 0, 0, usmClock, payload)
	if err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), chunk...)

	if err := encryptChunkPayloadInPlace(chunk, keys); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(chunk[:chunkHeaderSize], before[:chunkHeaderSize]) {
		t.Fatal("USM chunk header changed during encryption")
	}
	padding := int(chunk[10])<<8 | int(chunk[11])
	payloadStart := chunkHeaderSize
	payloadEnd := len(chunk) - padding
	if !bytes.Equal(chunk[payloadStart:payloadStart+0x140], before[payloadStart:payloadStart+0x140]) {
		t.Fatal("audio prefix changed during encryption")
	}
	if bytes.Equal(chunk[payloadStart+0x140:payloadEnd], before[payloadStart+0x140:payloadEnd]) {
		t.Fatal("audio encrypted region did not change")
	}
	if !bytes.Equal(chunk[payloadEnd:], before[payloadEnd:]) {
		t.Fatal("USM chunk padding changed during encryption")
	}
}

func TestEncryptChunkSkipsMetadataAndSectionEnd(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	payload := bytes.Repeat([]byte{0x5a}, 0x300)
	for _, tc := range []struct {
		name        string
		id          string
		payloadType byte
	}{
		{name: "metadata", id: "@SFV", payloadType: 3},
		{name: "section_end", id: "@SFA", payloadType: 2},
		{name: "audio_header", id: "@SFA", payloadType: 1},
		{name: "unknown_chunk", id: "@XYZ", payloadType: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunk, err := makeStreamChunk(tc.id, 0, tc.payloadType, 0, usmClock, payload)
			if err != nil {
				t.Fatal(err)
			}
			before := append([]byte(nil), chunk...)
			if err := encryptChunkPayloadInPlace(chunk, keys); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(chunk, before) {
				t.Fatal("ineligible chunk was modified")
			}
		})
	}
}

func TestWriteFileChunkWithEncryptionMatchesInMemoryChunk(t *testing.T) {
	keys := deriveEncryptionKeys(testEncryptionKey)
	payload := make([]byte, videoEncryptMinSize+137)
	for i := range payload {
		payload[i] = byte(i*29 + 0x17)
	}
	path := filepath.Join(t.TempDir(), "video.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	var got bytes.Buffer
	if err := writeFileChunkWithEncryption(&got, "@SFV", 0, 0, 123, 3000, src, 0, int64(len(payload)), &keys); err != nil {
		t.Fatal(err)
	}
	wantPayload := append([]byte(nil), payload...)
	encryptVideoPayloadInPlace(wantPayload, keys.video)
	want, err := makeStreamChunk("@SFV", 0, 0, 123, 3000, wantPayload)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("encrypted file-backed chunk differs: got %d bytes, want %d", got.Len(), len(want))
	}

	// Ensure the source is still readable and the implementation did not need
	// to mutate the file-backed input.
	readBack := make([]byte, len(payload))
	if _, err := io.ReadFull(io.NewSectionReader(src, 0, int64(len(payload))), readBack); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readBack, payload) {
		t.Fatal("source media file was modified")
	}
}
