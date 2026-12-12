package usm

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
)

type scheduledChunk struct {
	frameTime uint32
	priority  int
	frame     int
	keyframe  bool
	video     bool
	data      []byte
}

func MuxFiles(videoPath, audioPath, outputPath string, cfg Config) (Stats, error) {
	ctx := context.Background()
	video, err := readVideo(ctx, videoPath, cfg.FFmpeg, cfg.FFprobe)
	if err != nil {
		return Stats{}, err
	}
	audio, err := readADX(audioPath)
	if err != nil {
		return Stats{}, err
	}
	audioPackets, err := audio.packets()
	if err != nil {
		return Stats{}, err
	}

	videoInfo, err := os.Stat(videoPath)
	if err != nil {
		return Stats{}, fmt.Errorf("stat video input: %w", err)
	}
	audioInfo, err := os.Stat(audioPath)
	if err != nil {
		return Stats{}, fmt.Errorf("stat audio input: %w", err)
	}

	videoRateField := video.Rate.frameRateField()
	streamChunks := make([]scheduledChunk, 0, len(video.Frames)+len(audioPackets))
	videoBytes := 0
	maxVideoPayload := 0
	maxVideoChunk := 0
	keyframeCount := 0
	for i, frame := range video.Frames {
		chunk, err := makeStreamChunk("@SFV", 0, 0, video.Rate.frameTime(i), videoRateField, frame)
		if err != nil {
			return Stats{}, fmt.Errorf("write video frame %d: %w", i, err)
		}
		isKeyframe := i < len(video.Keys) && video.Keys[i]
		if isKeyframe {
			keyframeCount++
		}
		streamChunks = append(streamChunks, scheduledChunk{
			frameTime: video.Rate.frameTime(i), priority: 0,
			frame: i, keyframe: isKeyframe, video: true, data: chunk,
		})
		videoBytes += len(frame)
		if len(frame) > maxVideoPayload {
			maxVideoPayload = len(frame)
		}
		if len(chunk) > maxVideoChunk {
			maxVideoChunk = len(chunk)
		}
	}

	maxAudioPayload := 0
	maxAudioChunk := 0
	for i, packet := range audioPackets {
		chunk, err := makeStreamChunk("@SFA", 0, 0, packet.FrameTime, usmClock, packet.Payload)
		if err != nil {
			return Stats{}, fmt.Errorf("write ADX packet %d: %w", i, err)
		}
		streamChunks = append(streamChunks, scheduledChunk{
			frameTime: packet.FrameTime, priority: 1, frame: i, video: false, data: chunk,
		})
		if len(packet.Payload) > maxAudioPayload {
			maxAudioPayload = len(packet.Payload)
		}
		if len(chunk) > maxAudioChunk {
			maxAudioChunk = len(chunk)
		}
	}

	// The ADX stream header is carried as the first audio stream-data packet.
	// FFmpeg's USM demuxer consumes it as ADX codec extradata, not as samples.
	adxHeaderChunk, err := makeStreamChunk("@SFA", 0, 0, 0, usmClock, audio.Header)
	if err != nil {
		return Stats{}, fmt.Errorf("write ADX extradata chunk: %w", err)
	}
	if len(adxHeaderChunk) > maxAudioChunk {
		maxAudioChunk = len(adxHeaderChunk)
	}

	sort.SliceStable(streamChunks, func(i, j int) bool {
		if streamChunks[i].frameTime != streamChunks[j].frameTime {
			return streamChunks[i].frameTime < streamChunks[j].frameTime
		}
		return streamChunks[i].priority < streamChunks[j].priority
	})

	videoDuration := float64(len(video.Frames)) / rationalToFloat(video.Rate)
	audioDuration := float64(audio.TotalSamples) / float64(audio.SampleRate)
	if videoDuration <= 0 || audioDuration <= 0 {
		return Stats{}, fmt.Errorf("invalid input duration: video=%0.6f audio=%0.6f", videoDuration, audioDuration)
	}
	videoBitrate := int32(math.Round(float64(videoBytes*8) / videoDuration))
	audioBitrate := int32(math.Round(float64(len(audio.Frames)*8) / audioDuration))
	combinedBitrate := videoBitrate + audioBitrate

	maxChunk := maxVideoChunk
	if maxAudioChunk > maxChunk {
		maxChunk = maxAudioChunk
	}
	globalMinbuf := int32(math.Round(float64(maxChunk) * 1.98746))
	if globalMinbuf%16 != 0 {
		globalMinbuf += 16 - globalMinbuf%16
	}

	// Video and audio header pages use the names and fields found in
	// independently generated USMs (WannaCRI's VIDEO_HDRINFO/AUDIO_HDRINFO).
	framerateNumerator := int32(math.Round(rationalToFloat(video.Rate) * 1000))
	videoHeaderPage := page("VIDEO_HDRINFO",
		i32("width", int32(video.Width)),
		i32("height", int32(video.Height)),
		i32("mat_width", int32(video.Width)),
		i32("mat_height", int32(video.Height)),
		i32("disp_width", int32(video.Width)),
		i32("disp_height", int32(video.Height)),
		i32("scrn_width", 0),
		i8("mpeg_dcprec", 0),
		i8("mpeg_codec", 1),
		i32("alpha_type", 0),
		i32("total_frames", int32(len(video.Frames))),
		i32("framerate_n", framerateNumerator),
		i32("framerate_d", 1000),
		i32("metadata_count", boolInt32(keyframeCount > 0)),
		i32("metadata_size", int32(keyframeCount)),
		i32("ixsize", int32(maxVideoChunk-8)),
		i32("pre_padding", 0),
		i32("max_picture_size", 0),
		i32("color_space", 0),
		i32("picture_type", 0),
	)
	audioHeaderPage := page("AUDIO_HDRINFO",
		i8("audio_codec", 2),
		i32("sampling_rate", int32(audio.SampleRate)),
		i32("num_channels", int32(audio.Channels)),
		i32("total_samples", int32(audio.TotalSamples)),
		i32("metadata_count", 0),
		i32("metadata_size", 0),
		i32("ixsize", int32(maxAudioChunk-8)),
		i8("ambisonics", 0),
	)

	videoHeaderUTF, err := packUTF([]utfPage{videoHeaderPage})
	if err != nil {
		return Stats{}, fmt.Errorf("pack video header @UTF: %w", err)
	}
	audioHeaderUTF, err := packUTF([]utfPage{audioHeaderPage})
	if err != nil {
		return Stats{}, fmt.Errorf("pack audio header @UTF: %w", err)
	}
	videoHeaderChunk, err := makeChunk("@SFV", 0, 1, 0, videoRateField, videoHeaderUTF, 0x18)
	if err != nil {
		return Stats{}, err
	}
	audioHeaderChunk, err := makeChunk("@SFA", 0, 1, 0, usmClock, audioHeaderUTF, 0x08)
	if err != nil {
		return Stats{}, err
	}
	videoHeaderEnd, err := makeSectionEnd("@SFV", 0, videoRateField, "#HEADER END     ===============")
	if err != nil {
		return Stats{}, err
	}
	audioHeaderEnd, err := makeSectionEnd("@SFA", 0, usmClock, "#HEADER END     ===============")
	if err != nil {
		return Stats{}, err
	}
	videoContentsEnd, err := makeSectionEnd("@SFV", 0, videoRateField, "#CONTENTS END   ===============")
	if err != nil {
		return Stats{}, err
	}
	audioContentsEnd, err := makeSectionEnd("@SFA", 0, usmClock, "#CONTENTS END   ===============")
	if err != nil {
		return Stats{}, err
	}

	preludeChunks := [][]byte{videoHeaderChunk, audioHeaderChunk, videoHeaderEnd, audioHeaderEnd}
	preludeSize := totalChunkSize(preludeChunks)

	// VIDEO_SEEKINFO records point to absolute file offsets of MPEG-1 I-pictures.
	// Its UTF payload size is independent of the actual offset values, so build
	// a zero-offset template to determine the metadata section's fixed size.
	var seekTemplate []utfPage
	if keyframeCount > 0 {
		seekTemplate = make([]utfPage, 0, keyframeCount)
		for i := range video.Frames {
			if i < len(video.Keys) && video.Keys[i] {
				// packUTF stores a field in the shared area when every row has
				// the same value, and in the per-row area otherwise. Give the
				// placeholder offsets distinct values so ofs_byte is encoded as
				// per-row data in this sizing pass, just as it will be after the
				// real absolute offsets are patched in below. Using zero for all
				// placeholders can change the @UTF layout (and chunk size) when
				// the real offsets are different.
				placeholderOffset := int64(len(seekTemplate) + 1)
				seekTemplate = append(seekTemplate, page("VIDEO_SEEKINFO",
					i64("ofs_byte", placeholderOffset), u32("ofs_frmid", uint32(i)), u16("num_skip", 0), u16("resv", 0),
				))
			}
		}
	}
	var seekMetadataTemplate []byte
	if len(seekTemplate) > 0 {
		utfData, err := packUTF(seekTemplate)
		if err != nil {
			return Stats{}, fmt.Errorf("pack VIDEO_SEEKINFO template: %w", err)
		}
		seekMetadataTemplate, err = makeChunk("@SFV", 0, 3, 0, videoRateField, utfData, metadataPadding(len(utfData)))
		if err != nil {
			return Stats{}, err
		}
	}
	var metadataEnd []byte
	if len(seekTemplate) > 0 {
		metadataEnd, err = makeSectionEnd("@SFV", 0, videoRateField, "#METADATA END   ===============")
		if err != nil {
			return Stats{}, err
		}
	}
	metadataSize := len(seekMetadataTemplate) + len(metadataEnd)
	mediaStart := int64(sectorSize + preludeSize + metadataSize)
	mediaCursor := mediaStart + int64(len(adxHeaderChunk))
	seekPages := make([]utfPage, 0, keyframeCount)
	for _, chunk := range streamChunks {
		if chunk.video && chunk.keyframe {
			seekPages = append(seekPages, page("VIDEO_SEEKINFO",
				i64("ofs_byte", mediaCursor),
				u32("ofs_frmid", uint32(chunk.frame)),
				u16("num_skip", 0),
				u16("resv", 0),
			))
		}
		mediaCursor += int64(len(chunk.data))
	}

	var metadataChunks [][]byte
	if len(seekPages) > 0 {
		seekUTF, err := packUTF(seekPages)
		if err != nil {
			return Stats{}, fmt.Errorf("pack VIDEO_SEEKINFO: %w", err)
		}
		seekChunk, err := makeChunk("@SFV", 0, 3, 0, videoRateField, seekUTF, metadataPadding(len(seekUTF)))
		if err != nil {
			return Stats{}, err
		}
		metadataChunks = append(metadataChunks, seekChunk, metadataEnd)
		if len(seekChunk)+len(metadataEnd) != metadataSize {
			return Stats{}, fmt.Errorf("internal error: seek metadata size changed during offset patching")
		}
	}

	fileSize := int64(sectorSize + preludeSize + metadataSize + len(adxHeaderChunk) + len(videoContentsEnd) + len(audioContentsEnd))
	for _, chunk := range streamChunks {
		fileSize += int64(len(chunk.data))
	}
	if fileSize > math.MaxInt32 {
		return Stats{}, fmt.Errorf("output exceeds the current 2 GiB CRID metadata limit: %d bytes", fileSize)
	}

	outputName := filepath.Base(outputPath)
	videoFields := []utfField{
		str("filename", filepath.Base(videoPath)),
		i32("filesize", int32(videoInfo.Size())),
		i32("datasize", 0),
		i32("stmid", videoStreamID),
		i16("chno", 0),
		i16("minchk", 3),
		i32("minbuf", int32(maxVideoPayload)),
		i32("avbps", videoBitrate),
	}
	audioFields := []utfField{
		str("filename", filepath.Base(audioPath)),
		i32("filesize", int32(audioInfo.Size())),
		i32("datasize", 0),
		i32("stmid", audioStreamID),
		i16("chno", 0),
		i16("minchk", 1),
		i32("minbuf", int32(maxAudioPayload)),
		i32("avbps", audioBitrate),
	}
	globalFields := []utfField{
		str("filename", outputName),
		i32("filesize", int32(fileSize)),
		i32("datasize", 0),
		i32("stmid", 0),
		i16("chno", -1),
		i16("minchk", 1),
		i32("minbuf", globalMinbuf),
		i32("avbps", combinedBitrate),
	}
	cridPages := []utfPage{
		page("CRIUSF_DIR_STREAM", globalFields...),
		page("CRIUSF_DIR_STREAM", videoFields...),
		page("CRIUSF_DIR_STREAM", audioFields...),
	}
	cridUTF, err := packUTF(cridPages)
	if err != nil {
		return Stats{}, fmt.Errorf("pack CRID directory @UTF: %w", err)
	}
	cridPadding := sectorSize - chunkHeaderSize - len(cridUTF)
	if cridPadding < 0 {
		return Stats{}, fmt.Errorf("CRID directory page exceeds 0x800-byte header sector (%d bytes)", len(cridUTF))
	}
	cridChunk, err := makeChunk("CRID", 0, 1, 0, 0, cridUTF, cridPadding)
	if err != nil {
		return Stats{}, err
	}
	if len(cridChunk) != sectorSize {
		return Stats{}, fmt.Errorf("internal error: CRID sector is %d bytes, expected %d", len(cridChunk), sectorSize)
	}

	// Assemble in a temporary file so a failed mux never leaves a truncated output.
	outputDir := filepath.Dir(outputPath)
	if outputDir == "" {
		outputDir = "."
	}
	tmp, err := os.CreateTemp(outputDir, ".usmmux-*.tmp")
	if err != nil {
		return Stats{}, fmt.Errorf("create temporary output: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	write := func(label string, b []byte) error {
		if _, err := tmp.Write(b); err != nil {
			return fmt.Errorf("write %s: %w", label, err)
		}
		return nil
	}
	if err := write("CRID chunk", cridChunk); err != nil {
		return Stats{}, err
	}
	for i, chunk := range preludeChunks {
		if err := write(fmt.Sprintf("header chunk %d", i), chunk); err != nil {
			return Stats{}, err
		}
	}
	for i, chunk := range metadataChunks {
		if err := write(fmt.Sprintf("metadata chunk %d", i), chunk); err != nil {
			return Stats{}, err
		}
	}
	if err := write("ADX extradata", adxHeaderChunk); err != nil {
		return Stats{}, err
	}
	for i, chunk := range streamChunks {
		if err := write(fmt.Sprintf("media chunk %d", i), chunk.data); err != nil {
			return Stats{}, err
		}
	}
	if err := write("video contents end", videoContentsEnd); err != nil {
		return Stats{}, err
	}
	if err := write("audio contents end", audioContentsEnd); err != nil {
		return Stats{}, err
	}
	if err := tmp.Sync(); err != nil {
		return Stats{}, fmt.Errorf("sync output: %w", err)
	}
	actualSize, err := tmp.Seek(0, os.SEEK_CUR)
	if err != nil {
		return Stats{}, err
	}
	if actualSize != fileSize {
		return Stats{}, fmt.Errorf("internal size mismatch: CRID declares %d bytes, wrote %d", fileSize, actualSize)
	}
	if err := tmp.Close(); err != nil {
		return Stats{}, fmt.Errorf("close temporary output: %w", err)
	}
	if err := os.Rename(tmpName, outputPath); err != nil {
		return Stats{}, fmt.Errorf("install output: %w", err)
	}

	return Stats{
		FileSize: fileSize,
		Width:    video.Width, Height: video.Height,
		FrameRate: video.Rate.String(), VideoFrames: len(video.Frames), VideoBytes: videoBytes,
		SampleRate: audio.SampleRate, Channels: audio.Channels,
		AudioSamples: audio.TotalSamples, AudioBytes: len(audio.Frames),
	}, nil
}

func boolInt32(v bool) int32 {
	if v {
		return 1
	}
	return 0
}

func metadataPadding(payloadSize int) int {
	size := chunkHeaderSize + payloadSize
	if size <= 0xF0 {
		return 0xF0 - size
	}
	return (8 - size%8) % 8
}

func totalChunkSize(chunks [][]byte) int {
	n := 0
	for _, chunk := range chunks {
		n += len(chunk)
	}
	return n
}
