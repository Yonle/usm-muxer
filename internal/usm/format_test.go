package usm

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestMakeChunkLayout(t *testing.T) {
	payload := []byte{1, 2, 3, 4, 5}
	chunk, err := makeStreamChunk("@SFV", 7, 0, 123, 3000, payload)
	if err != nil {
		t.Fatal(err)
	}
	if string(chunk[:4]) != "@SFV" {
		t.Fatalf("chunk ID = %q", chunk[:4])
	}
	if got := binary.BigEndian.Uint32(chunk[4:8]); got != uint32(len(chunk)-8) {
		t.Fatalf("declared chunk size %d, actual %d", got, len(chunk)-8)
	}
	if chunk[9] != payloadOffset {
		t.Fatalf("payload offset = %d, want %d", chunk[9], payloadOffset)
	}
	if chunk[12] != 7 || chunk[15] != 0 {
		t.Fatalf("channel/payload type = %d/%d", chunk[12], chunk[15])
	}
	if got := binary.BigEndian.Uint32(chunk[16:20]); got != 123 {
		t.Fatalf("frame time = %d, want 123", got)
	}
	if got := binary.BigEndian.Uint32(chunk[20:24]); got != 3000 {
		t.Fatalf("frame rate = %d, want 3000", got)
	}
	padding := int(binary.BigEndian.Uint16(chunk[10:12]))
	if len(chunk)%0x20 != 0 {
		t.Fatalf("chunk is not 0x20 aligned: len=%d padding=%d", len(chunk), padding)
	}
	if !bytes.Equal(chunk[0x20:0x20+len(payload)], payload) {
		t.Fatal("payload bytes changed")
	}
}

func TestPackUTFSinglePage(t *testing.T) {
	got, err := packUTF([]utfPage{page("VIDEO_HDRINFO", i8("mpeg_codec", 1), i32("width", 320), str("name", "clip.m1v"))})
	if err != nil {
		t.Fatal(err)
	}
	if string(got[:4]) != "@UTF" {
		t.Fatalf("signature = %q", got[:4])
	}
	if int(binary.BigEndian.Uint32(got[4:8])) != len(got)-8 {
		t.Fatal("@UTF payload size does not match table length")
	}
	uniqueOffset := int(binary.BigEndian.Uint32(got[8:12]))
	stringsOffset := int(binary.BigEndian.Uint32(got[12:16]))
	byteOffset := int(binary.BigEndian.Uint32(got[16:20]))
	pageNameOffset := int(binary.BigEndian.Uint32(got[20:24]))
	columns := int(binary.BigEndian.Uint16(got[24:26]))
	rows := int(binary.BigEndian.Uint32(got[28:32]))
	if columns != 3 || rows != 1 {
		t.Fatalf("columns/rows = %d/%d, want 3/1", columns, rows)
	}
	if uniqueOffset < 32 || stringsOffset < uniqueOffset || byteOffset < stringsOffset {
		t.Fatalf("invalid offsets unique=%d strings=%d bytes=%d", uniqueOffset, stringsOffset, byteOffset)
	}
	stringArray := got[8+stringsOffset : 8+byteOffset]
	if !bytes.Equal(stringArray[pageNameOffset:pageNameOffset+len("VIDEO_HDRINFO")], []byte("VIDEO_HDRINFO")) {
		t.Fatal("page name offset does not point to VIDEO_HDRINFO")
	}
}

func TestPackUTFRecurringFields(t *testing.T) {
	pages := []utfPage{
		page("CRIUSF_DIR_STREAM", str("filename", "movie.usm"), i32("datasize", 0), i32("stmid", videoStreamID)),
		page("CRIUSF_DIR_STREAM", str("filename", "movie.usm"), i32("datasize", 0), i32("stmid", audioStreamID)),
	}
	got, err := packUTF(pages)
	if err != nil {
		t.Fatal(err)
	}
	sharedBytes := int(binary.BigEndian.Uint32(got[8:12])) - 24
	// The shared schema contains three 5-byte descriptors plus two recurring
	// values (the string offset and datasize); stmid differs and is per-page.
	if sharedBytes != 5*3+4+4 {
		t.Fatalf("shared array size = %d, want %d", sharedBytes, 23)
	}
	if rows := binary.BigEndian.Uint32(got[28:32]); rows != 2 {
		t.Fatalf("row count = %d, want 2", rows)
	}
}

func TestSplitMPEG1Pictures(t *testing.T) {
	data := []byte{
		0xaa, 0xbb, // sequence/GOP bytes before the first picture
		0, 0, 1, 0, 0, 0x08, 0x11, // I picture
		0, 0, 1, 0, 0, 0x10, 0x22, // P picture
		0, 0, 1, 0, 0, 0x18, 0x33, // B picture
	}
	frames, keys := splitMPEG1Pictures(data)
	if len(frames) != 3 || len(keys) != 3 {
		t.Fatalf("got %d frames and %d flags, want 3", len(frames), len(keys))
	}
	if !keys[0] || keys[1] || keys[2] {
		t.Fatalf("keyframe flags = %v, want [true false false]", keys)
	}
	if !bytes.Equal(bytes.Join(frames, nil), data) {
		t.Fatal("split/join did not preserve the elementary stream")
	}
}

func TestReadADXAndPacketize(t *testing.T) {
	header := make([]byte, 36)
	binary.BigEndian.PutUint16(header[0:2], 0x8000)
	binary.BigEndian.PutUint16(header[2:4], 32) // header size is field + 4
	header[4] = 3
	header[5] = 18
	header[6] = 4
	header[7] = 1
	binary.BigEndian.PutUint32(header[8:12], 48000)
	binary.BigEndian.PutUint32(header[12:16], 64)
	header[18] = 3
	header[19] = 0
	copy(header[30:36], []byte("(c)CRI"))
	payload := bytes.Repeat([]byte{0x55}, 2*18)
	input := append(header, payload...)
	path := filepath.Join(t.TempDir(), "test.adx")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatal(err)
	}

	adx, err := readADX(path)
	if err != nil {
		t.Fatal(err)
	}
	if adx.SampleRate != 48000 || adx.Channels != 1 || adx.TotalSamples != 64 {
		t.Fatalf("unexpected parsed ADX metadata: %+v", adx)
	}
	packets, err := adx.packets()
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 1 || !bytes.Equal(packets[0].Payload, payload) {
		t.Fatalf("ADX packetization did not preserve %d bytes", len(payload))
	}
}

func TestSeekMetadataSizeStableWhenOffsetsArePatched(t *testing.T) {
	const count = 24
	templatePages := make([]utfPage, 0, count)
	patchedPages := make([]utfPage, 0, count)
	for i := 0; i < count; i++ {
		frame := uint32(i * 12)
		templatePages = append(templatePages, page("VIDEO_SEEKINFO",
			i64("ofs_byte", int64(i+1)), u32("ofs_frmid", frame), u16("num_skip", 0), u16("resv", 0),
		))
		patchedPages = append(patchedPages, page("VIDEO_SEEKINFO",
			i64("ofs_byte", int64(0x100000+i*0x20000)), u32("ofs_frmid", frame), u16("num_skip", 0), u16("resv", 0),
		))
	}

	templateUTF, err := packUTF(templatePages)
	if err != nil {
		t.Fatal(err)
	}
	patchedUTF, err := packUTF(patchedPages)
	if err != nil {
		t.Fatal(err)
	}
	frameRate := uint32(3000)
	templateChunk, err := makeChunk("@SFV", 0, 3, 0, frameRate, templateUTF, metadataPadding(len(templateUTF)))
	if err != nil {
		t.Fatal(err)
	}
	patchedChunk, err := makeChunk("@SFV", 0, 3, 0, frameRate, patchedUTF, metadataPadding(len(patchedUTF)))
	if err != nil {
		t.Fatal(err)
	}
	if len(templateChunk) != len(patchedChunk) {
		t.Fatalf("seek metadata chunk size changed after offset patching: template=%d patched=%d", len(templateChunk), len(patchedChunk))
	}
}
