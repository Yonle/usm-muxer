package usm

import (
	"bytes"
	"encoding/binary"
	"fmt"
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

func TestWriteFileChunkMatchesInMemoryChunk(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a, 0xa5, 0x11, 0x22}, 128*1024)
	path := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	var got bytes.Buffer
	if err := writeFileChunk(&got, "@SFV", 0, 0, 123, 6000, src, 0, int64(len(payload))); err != nil {
		t.Fatal(err)
	}
	want, err := makeStreamChunk("@SFV", 0, 0, 123, 6000, payload)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("file-backed chunk differs from in-memory chunk: got %d bytes, want %d", got.Len(), len(want))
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

func TestScanMPEG1Pictures(t *testing.T) {
	data := []byte{
		0xaa, 0xbb, // sequence/GOP bytes before the first picture
		0, 0, 1, 0, 0, 0x08, 0x11, // I picture
		0, 0, 1, 0, 0, 0x10, 0x22, // P picture
		0, 0, 1, 0, 0, 0x18, 0x33, // B picture
	}
	frames, err := scanMPEG1Pictures(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 3 {
		t.Fatalf("got %d frames, want 3", len(frames))
	}
	if !frames[0].Key || frames[1].Key || frames[2].Key {
		t.Fatalf("keyframe flags = [%v %v %v], want [true false false]", frames[0].Key, frames[1].Key, frames[2].Key)
	}
	var rebuilt []byte
	for _, frame := range frames {
		rebuilt = append(rebuilt, data[frame.Offset:frame.Offset+frame.Size]...)
	}
	if !bytes.Equal(rebuilt, data) {
		t.Fatalf("frame references did not cover the original elementary stream: frames=%+v rebuilt=%x want=%x", frames, rebuilt, data)
	}
}

func TestScanMPEG1PictureStartCodeAcrossBufferBoundary(t *testing.T) {
	prefix := bytes.Repeat([]byte{0x55}, 256*1024-2)
	data := append(prefix, []byte{0, 0, 1, 0, 0, 0x08, 0x11, 0, 0, 1, 0, 0, 0x10, 0x22}...)
	frames, err := scanMPEG1Pictures(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || !frames[0].Key || frames[1].Key {
		t.Fatalf("unexpected frame scan result: %+v", frames)
	}
}

func TestScanH264AccessUnits(t *testing.T) {
	var data []byte
	appendNAL := func(startCode []byte, header byte, payload ...byte) {
		data = append(data, startCode...)
		data = append(data, header)
		data = append(data, payload...)
	}

	// First unit carries parameter sets and an IDR picture with two slices.
	appendNAL([]byte{0, 0, 0, 1}, 0x09, 0xf0) // AUD
	appendNAL([]byte{0, 0, 1}, 0x67, 0x42)    // SPS
	appendNAL([]byte{0, 0, 1}, 0x68, 0xce)    // PPS
	appendNAL([]byte{0, 0, 1}, 0x65, 0x88)    // IDR slice 1
	appendNAL([]byte{0, 0, 1}, 0x65, 0x99)    // IDR slice 2

	// Second unit has two non-IDR slices.
	appendNAL([]byte{0, 0, 0, 1}, 0x09, 0xf0) // AUD
	appendNAL([]byte{0, 0, 1}, 0x41, 0xaa)
	appendNAL([]byte{0, 0, 1}, 0x41, 0xbb)

	// Third unit is another IDR random-access point.
	appendNAL([]byte{0, 0, 1}, 0x09, 0xf0) // AUD
	appendNAL([]byte{0, 0, 1}, 0x65, 0xcc)

	frames, err := scanH264AccessUnits(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 3 {
		t.Fatalf("got %d access units, want 3: %+v", len(frames), frames)
	}
	if !frames[0].Key || frames[1].Key || !frames[2].Key {
		t.Fatalf("IDR flags = [%v %v %v], want [true false true]", frames[0].Key, frames[1].Key, frames[2].Key)
	}

	var rebuilt []byte
	for _, frame := range frames {
		rebuilt = append(rebuilt, data[frame.Offset:frame.Offset+frame.Size]...)
	}
	if !bytes.Equal(rebuilt, data) {
		t.Fatal("access-unit references did not cover the original elementary stream")
	}
}

func TestScanH264AccessUnitDelimiterAcrossBufferBoundary(t *testing.T) {
	data := []byte{0, 0, 1, 0x09, 0xf0}
	data = append(data, bytes.Repeat([]byte{0x55}, 256*1024-len(data)-2)...)
	data = append(data, 0, 0, 0, 1, 0x09, 0xf0, 0, 0, 1, 0x65, 0x88)

	frames, err := scanH264AccessUnits(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || frames[0].Key || !frames[1].Key {
		t.Fatalf("unexpected access-unit scan result: %+v", frames)
	}
	if frames[0].Size+frames[1].Size != int64(len(data)) {
		t.Fatalf("access-unit sizes do not cover stream: %+v", frames)
	}
}

func TestScanIVFFrames(t *testing.T) {
	var data []byte
	header := make([]byte, 32)
	copy(header[:4], "DKIF")
	binary.LittleEndian.PutUint16(header[6:8], 32)
	copy(header[8:12], "VP90")
	data = append(data, header...)

	appendFrame := func(timestamp uint64, payload []byte) int64 {
		pos := int64(len(data))
		var frameHeader [12]byte
		binary.LittleEndian.PutUint32(frameHeader[:4], uint32(len(payload)))
		binary.LittleEndian.PutUint64(frameHeader[4:12], timestamp)
		data = append(data, frameHeader[:]...)
		data = append(data, payload...)
		return pos
	}
	firstPos := appendFrame(0, []byte{0x10, 0x20, 0x30})
	secondPos := appendFrame(1, []byte{0x40, 0x50})

	packets := []videoProbePacket{
		{Pos: "32", Size: "3", Flags: "K_"},
		{Pos: "" + fmt.Sprint(secondPos), Size: "2", Flags: "__"},
	}
	frames, err := scanIVFFrames(bytes.NewReader(data), int64(len(data)), packets)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2", len(frames))
	}
	if frames[0].Offset != 0 || frames[0].Size != secondPos {
		t.Fatalf("first VP9 packet = %+v, want offset 0 size %d (including IVF file header)", frames[0], secondPos)
	}
	if frames[1].Offset != secondPos || frames[1].Size != int64(len(data))-secondPos {
		t.Fatalf("second VP9 packet = %+v, want offset %d size %d", frames[1], secondPos, int64(len(data))-secondPos)
	}
	if !frames[0].Key || frames[1].Key {
		t.Fatalf("VP9 keyframe flags = [%v %v], want [true false]", frames[0].Key, frames[1].Key)
	}

	var rebuilt []byte
	for _, frame := range frames {
		rebuilt = append(rebuilt, data[frame.Offset:frame.Offset+frame.Size]...)
	}
	if !bytes.Equal(rebuilt, data) {
		t.Fatal("VP9 IVF packet ranges did not reconstruct the original IVF file")
	}
	if firstPos != 32 {
		t.Fatalf("fixture first packet position = %d, want 32", firstPos)
	}
}

func TestScanIVFSingleFrameIncludesFileHeader(t *testing.T) {
	data := make([]byte, 32)
	copy(data[:4], "DKIF")
	binary.LittleEndian.PutUint16(data[6:8], 32)
	copy(data[8:12], "VP90")
	var frameHeader [12]byte
	binary.LittleEndian.PutUint32(frameHeader[:4], 3)
	data = append(data, frameHeader[:]...)
	data = append(data, 0xaa, 0xbb, 0xcc)

	frames, err := scanIVFFrames(bytes.NewReader(data), int64(len(data)), []videoProbePacket{
		{Pos: "32", Size: "3", Flags: "K_"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || frames[0].Offset != 0 || frames[0].Size != int64(len(data)) || !frames[0].Key {
		t.Fatalf("single-frame IVF descriptor = %+v", frames)
	}
}

func TestScanIVFRejectsInvalidPacketLayout(t *testing.T) {
	data := make([]byte, 32)
	copy(data[:4], "DKIF")
	binary.LittleEndian.PutUint16(data[6:8], 32)
	copy(data[8:12], "VP90")
	var frameHeader [12]byte
	binary.LittleEndian.PutUint32(frameHeader[:4], 1)
	data = append(data, frameHeader[:]...)
	data = append(data, 0xaa)
	binary.LittleEndian.PutUint32(frameHeader[:4], 1)
	data = append(data, frameHeader[:]...)
	data = append(data, 0xbb)

	_, err := scanIVFFrames(bytes.NewReader(data), int64(len(data)), []videoProbePacket{
		{Pos: "32", Size: "1", Flags: "K_"},
		{Pos: "46", Size: "1", Flags: "__"}, // Actual next frame begins at 45.
	})
	if err == nil {
		t.Fatal("expected invalid IVF packet layout error")
	}
}

func TestVP9HeaderMetadataValues(t *testing.T) {
	vp9 := &videoInput{Codec: videoCodecVP9}
	if got := vp9.dcPrecision(); got != 0 {
		t.Fatalf("VP9 mpeg_dcprec = %d, want 0", got)
	}
	if got := vp9.cridFormatVersion(); got != 16777984 {
		t.Fatalf("VP9 CRID fmtver = %d, want 16777984", got)
	}
	if got := (&videoInput{Codec: videoCodecH264}).dcPrecision(); got != 11 {
		t.Fatalf("H.264 mpeg_dcprec changed to %d, want 11", got)
	}
	if got := (&videoInput{Codec: videoCodecMPEG1}).cridFormatVersion(); got != 0 {
		t.Fatalf("MPEG-1 CRID fmtver = %d, want 0", got)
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
	defer adx.Close()
	if adx.SampleRate != 48000 || adx.Channels != 1 || adx.TotalSamples != 64 {
		t.Fatalf("unexpected parsed ADX metadata: %+v", adx)
	}
	packets, err := adx.packets()
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 2 || packets[0].Offset != int64(len(header)) || packets[0].Size != int64(len(payload)) {
		t.Fatalf("unexpected ADX packet descriptors: %+v", packets)
	}
	if !packets[1].EndOfStream || packets[1].Offset != int64(len(header)+len(payload)) || packets[1].Size != int64(len(adxEOFFrame)) {
		t.Fatalf("unexpected ADX EOF descriptor: %+v", packets[1])
	}
	got := make([]byte, packets[0].Size)
	if _, err := adx.File.ReadAt(got, packets[0].Offset); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ADX packet read did not preserve %d bytes", len(payload))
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
