package usm

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
)

type mediaPacket struct {
	Video       bool
	Index       int
	FrameTime   uint32
	Offset      int64
	Size        int64
	Keyframe    bool
	EndOfStream bool
}

// walkInterleaved merges the two already ordered packet timelines. It stores
// no media payloads and preserves the previous tie-breaker: video is written
// before audio when both packets have the same timestamp.
func walkInterleaved(videoFrames []videoFrame, rate Rational, audioPackets []audioPacket, visit func(mediaPacket) error) error {
	vi, ai := 0, 0
	for vi < len(videoFrames) || ai < len(audioPackets) {
		writeVideo := ai >= len(audioPackets)
		if vi < len(videoFrames) && ai < len(audioPackets) {
			writeVideo = rate.frameTime(vi) <= audioPackets[ai].FrameTime
		}

		if writeVideo {
			frame := videoFrames[vi]
			packet := mediaPacket{
				Video: true, Index: vi,
				FrameTime: rate.frameTime(vi),
				Offset:    frame.Offset, Size: frame.Size, Keyframe: frame.Key,
			}
			if err := visit(packet); err != nil {
				return err
			}
			vi++
			continue
		}

		packet := audioPackets[ai]
		if err := visit(mediaPacket{
			Video:       false,
			Index:       ai,
			FrameTime:   packet.FrameTime,
			Offset:      packet.Offset,
			Size:        packet.Size,
			EndOfStream: packet.EndOfStream,
		}); err != nil {
			return err
		}
		ai++
	}
	return nil
}

func MuxFiles(videoPath, audioPath, outputPath string, cfg Config) (Stats, error) {
	var encryption *encryptionKeys
	if cfg.EncryptionKey != 0 {
		derived := deriveEncryptionKeys(cfg.EncryptionKey)
		encryption = &derived
	}

	ctx := context.Background()
	video, err := readVideo(ctx, videoPath, cfg.FFmpeg, cfg.FFprobe)
	if err != nil {
		return Stats{}, err
	}
	defer video.Close()

	audio, err := readADX(audioPath)
	if err != nil {
		return Stats{}, err
	}
	defer audio.Close()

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
	videoBytes := int64(0)
	maxVideoPayload := int64(0)
	maxVideoChunk := int64(0)
	keyframeCount := 0
	for _, frame := range video.Frames {
		videoBytes += frame.Size
		if frame.Size > maxVideoPayload {
			maxVideoPayload = frame.Size
		}
		chunkSize, err := streamChunkSize(frame.Size)
		if err != nil {
			return Stats{}, fmt.Errorf("video picture chunk: %w", err)
		}
		if chunkSize > maxVideoChunk {
			maxVideoChunk = chunkSize
		}
		if frame.Key {
			keyframeCount++
		}
	}

	maxAudioPayload := int64(0)
	maxAudioChunk := int64(0)
	for _, packet := range audioPackets {
		if packet.Size > maxAudioPayload {
			maxAudioPayload = packet.Size
		}
		chunkSize, err := streamChunkSize(packet.Size)
		if err != nil {
			return Stats{}, fmt.Errorf("ADX packet chunk: %w", err)
		}
		if chunkSize > maxAudioChunk {
			maxAudioChunk = chunkSize
		}
	}

	// The ADX stream header is carried as the first audio stream-data packet.
	// FFmpeg's USM demuxer consumes it as ADX codec extradata, not as samples.
	adxHeaderChunk, err := makeStreamChunk("@SFA", 0, 0, 0, usmClock, audio.Header)
	if err != nil {
		return Stats{}, fmt.Errorf("write ADX extradata chunk: %w", err)
	}
	if int64(len(adxHeaderChunk)) > maxAudioChunk {
		maxAudioChunk = int64(len(adxHeaderChunk))
	}

	videoDuration := float64(len(video.Frames)) / rationalToFloat(video.Rate)
	audioDuration := float64(audio.TotalSamples) / float64(audio.SampleRate)
	if videoDuration <= 0 || audioDuration <= 0 {
		return Stats{}, fmt.Errorf("invalid input duration: video=%0.6f audio=%0.6f", videoDuration, audioDuration)
	}
	videoBitrate := int32(math.Round(float64(videoBytes*8) / videoDuration))
	audioBitrate := int32(math.Round(float64(audio.DataSize*8) / audioDuration))
	combinedBitrate := videoBitrate + audioBitrate

	maxChunk := maxVideoChunk
	if maxAudioChunk > maxChunk {
		maxChunk = maxAudioChunk
	}
	globalMinbuf := int32(math.Round(float64(maxChunk) * 1.98746))
	if globalMinbuf%16 != 0 {
		globalMinbuf += 16 - globalMinbuf%16
	}

	var seekMetadataTemplate []byte
	var metadataEnd []byte

	if keyframeCount > 0 {
		var seekTemplate []utfPage

		seekTemplate = make([]utfPage, 0, keyframeCount)

		for i, frame := range video.Frames {
			if frame.Key {
				placeholderOffset := int64(len(seekTemplate) + 1)

				seekTemplate = append(seekTemplate, page(
					"VIDEO_SEEKINFO",
					i64("ofs_byte", placeholderOffset),
					u32("ofs_frmid", uint32(i)),
					u16("num_skip", 0),
					u16("resv", 0),
				))
			}
		}

		utfData, err := packUTF(seekTemplate)
		if err != nil {
			return Stats{}, fmt.Errorf("pack VIDEO_SEEKINFO template: %w", err)
		}

		seekMetadataTemplate, err = makeChunk(
			"@SFV", 0, 3, 0,
			videoRateField,
			utfData,
			metadataPadding(len(utfData)),
		)
		if err != nil {
			return Stats{}, err
		}

		metadataEnd, err = makeSectionEnd(
			"@SFV", 0, videoRateField,
			"#METADATA END   ===============",
		)
		if err != nil {
			return Stats{}, err
		}
	}

	// Video and audio header pages use the names and fields found in
	// independently generated USMs (WannaCRI's VIDEO_HDRINFO/AUDIO_HDRINFO).
	framerateNumerator := int32(math.Round(rationalToFloat(video.Rate) * 1000))
	framerateDenominator := int32(1000)
	if video.Codec == videoCodecH264 {
		// CRI-generated H.264 headers preserve the source rational (for
		// example, 30000/1001) rather than normalizing it to a /1000 rate.
		framerateNumerator = int32(video.Rate.Num)
		framerateDenominator = int32(video.Rate.Den)
	}
	metadataCount := boolInt32(keyframeCount > 0)
	videoMetadataSize := int32(len(seekMetadataTemplate))
	if video.Codec == videoCodecVP9 {
		// WannaCRI's VP9 VIDEO_HDRINFO stores the number of seek records in
		// metadata_size (rather than the packed chunk byte length).
		metadataCount = 1
		videoMetadataSize = int32(keyframeCount)
	}
	videoHeaderPage := page("VIDEO_HDRINFO",
		i32("width", int32(video.Width)),
		i32("height", int32(video.Height)),
		i32("mat_width", int32(video.Width)),
		i32("mat_height", int32(video.Height)),
		i32("disp_width", int32(video.Width)),
		i32("disp_height", int32(video.Height)),
		i32("scrn_width", 0),
		i8("mpeg_dcprec", video.dcPrecision()),
		i8("mpeg_codec", int8(video.Codec)),
		i32("alpha_type", 0),
		i32("total_frames", int32(len(video.Frames))),
		i32("framerate_n", framerateNumerator),
		i32("framerate_d", framerateDenominator),
		i32("metadata_count", metadataCount),
		i32("metadata_size", videoMetadataSize),
		i32("ixsize", int32(maxVideoChunk-8)),
		i32("pre_padding", 0),
		i32("max_picture_size", 0),
		i32("color_space", 0),
		i32("picture_type", 0),
	)
	audioHeaderPage := page("AUDIO_HDRINFO",
		i8("audio_codec", 2),
		i32("sampling_rate", int32(audio.SampleRate)),
		i32("total_samples", int32(audio.TotalSamples)),
		i8("num_channels", int8(audio.Channels)),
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

	// Build a seek-metadata sizing template. Distinct placeholder offsets force
	// ofs_byte to remain a per-row column when the real offsets are substituted.
	var seekTemplate []utfPage
	if keyframeCount > 0 {
		seekTemplate = make([]utfPage, 0, keyframeCount)
		for i, frame := range video.Frames {
			if frame.Key {
				placeholderOffset := int64(len(seekTemplate) + 1)
				seekTemplate = append(seekTemplate, page("VIDEO_SEEKINFO",
					i64("ofs_byte", placeholderOffset), u32("ofs_frmid", uint32(i)), u16("num_skip", 0), u16("resv", 0),
				))
			}
		}
	}

	// Includes the type-3 chunk and metadata-end chunk for layout calculation.
	metadataSize := int64(len(seekMetadataTemplate) + len(metadataEnd))
	mediaStart := int64(sectorSize+preludeSize) + metadataSize
	mediaCursor := mediaStart + int64(len(adxHeaderChunk))
	seekPages := make([]utfPage, 0, keyframeCount)
	err = walkInterleaved(video.Frames, video.Rate, audioPackets, func(packet mediaPacket) error {
		if packet.Video && packet.Keyframe {
			seekPages = append(seekPages, page("VIDEO_SEEKINFO",
				i64("ofs_byte", mediaCursor),
				u32("ofs_frmid", uint32(packet.Index)),
				u16("num_skip", 0),
				u16("resv", 0),
			))
		}
		chunkSize, err := streamChunkSize(packet.Size)
		if err != nil {
			return err
		}
		mediaCursor += chunkSize
		return nil
	})
	if err != nil {
		return Stats{}, fmt.Errorf("calculate media layout: %w", err)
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
		if int64(len(seekChunk)+len(metadataEnd)) != metadataSize {
			return Stats{}, fmt.Errorf("internal error: seek metadata size changed during offset patching")
		}
	}

	fileSize := mediaCursor + int64(len(videoContentsEnd)+len(audioContentsEnd))
	if fileSize > math.MaxInt32 {
		return Stats{}, fmt.Errorf("output exceeds the current 2 GiB CRID metadata limit: %d bytes", fileSize)
	}

	outputName := filepath.Base(outputPath)
	videoFields := []utfField{
		i32("fmtver", video.cridFormatVersion()),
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
		i32("fmtver", 0),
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
		i32("fmtver", 0),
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

	// Assemble into a temporary file in the destination directory. Media data
	// is copied directly from the input spools in bounded-size buffers.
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
		if encryption != nil {
			if err := encryptChunkPayloadInPlace(b, *encryption); err != nil {
				return fmt.Errorf("encrypt %s: %w", label, err)
			}
		}
		if err := writeFull(tmp, b); err != nil {
			return fmt.Errorf("write %s: %w", label, err)
		}
		return nil
	}
	if err := write("CRID chunk", cridChunk); err != nil {
		_ = tmp.Close()
		return Stats{}, err
	}
	for i, chunk := range preludeChunks {
		if err := write(fmt.Sprintf("header chunk %d", i), chunk); err != nil {
			_ = tmp.Close()
			return Stats{}, err
		}
	}
	for i, chunk := range metadataChunks {
		if err := write(fmt.Sprintf("metadata chunk %d", i), chunk); err != nil {
			_ = tmp.Close()
			return Stats{}, err
		}
	}
	if err := write("ADX extradata", adxHeaderChunk); err != nil {
		_ = tmp.Close()
		return Stats{}, err
	}
	writeErr := walkInterleaved(video.Frames, video.Rate, audioPackets, func(packet mediaPacket) error {
		if packet.Video {
			if err := writeFileChunkWithEncryption(tmp, "@SFV", 0, 0, packet.FrameTime, videoRateField, video.File, packet.Offset, packet.Size, encryption); err != nil {
				return fmt.Errorf("write video picture %d: %w", packet.Index, err)
			}
			return nil
		}
		if packet.EndOfStream {
			chunk, err := makeStreamChunk(
				"@SFA", 0, 0,
				packet.FrameTime, usmClock,
				audio.EndFrame,
			)
			if err != nil {
				return fmt.Errorf("build ADX EOF chunk: %w", err)
			}
			return write("ADX EOF frame", chunk)
		}

		if err := writeFileChunkWithEncryption(
			tmp, "@SFA", 0, 0,
			packet.FrameTime, usmClock,
			audio.File, packet.Offset, packet.Size, encryption,
		); err != nil {
			return fmt.Errorf("write ADX packet %d: %w", packet.Index, err)
		}

		return nil
	})
	if writeErr != nil {
		_ = tmp.Close()
		return Stats{}, writeErr
	}
	if err := write("video contents end", videoContentsEnd); err != nil {
		_ = tmp.Close()
		return Stats{}, err
	}
	if err := write("audio contents end", audioContentsEnd); err != nil {
		_ = tmp.Close()
		return Stats{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return Stats{}, fmt.Errorf("sync output: %w", err)
	}
	actualSize, err := tmp.Seek(0, io.SeekCurrent)
	if err != nil {
		_ = tmp.Close()
		return Stats{}, err
	}
	if actualSize != fileSize {
		_ = tmp.Close()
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
		AudioSamples: audio.TotalSamples, AudioBytes: audio.DataSize,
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
