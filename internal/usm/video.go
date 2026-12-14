package usm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type videoFrame struct {
	Offset int64
	Size   int64
	Key    bool
}

type videoInput struct {
	File     *os.File
	TempPath string
	Codec    videoCodec
	Width    int
	Height   int
	Rate     Rational
	Frames   []videoFrame
	Size     int64
}

func (v *videoInput) dcPrecision() int8 {
	if v == nil {
		return 8
	}
	switch v.Codec {
	case videoCodecH264:
		// Observed in CRI-generated H.264 USMs. This field is retained even
		// though it is not used to decode H.264 itself.
		return 11
	case videoCodecVP9:
		// WannaCRI-generated VP9 USMs use zero for mpeg_dcprec.
		return 0
	default:
		return 8
	}
}

// cridFormatVersion returns the video stream's CRID fmtver value. WannaCRI
// uses 16777984 for VP9 streams and zero for MPEG-1/H.264 streams.
func (v *videoInput) cridFormatVersion() int32 {
	if v != nil && v.Codec == videoCodecVP9 {
		return 16777984
	}
	return 0
}

func (v *videoInput) Close() error {
	if v == nil {
		return nil
	}
	var closeErr error
	if v.File != nil {
		closeErr = v.File.Close()
		v.File = nil
	}
	var removeErr error
	if v.TempPath != "" {
		removeErr = os.Remove(v.TempPath)
		v.TempPath = ""
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
	}
	return errors.Join(closeErr, removeErr)
}

type videoProbeStream struct {
	CodecName    string `json:"codec_name"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	AvgFrameRate string `json:"avg_frame_rate"`
	RFrameRate   string `json:"r_frame_rate"`
}

type videoProbePacket struct {
	Pos   string `json:"pos"`
	Size  string `json:"size"`
	Flags string `json:"flags"`
}

type probeResult struct {
	Streams []videoProbeStream `json:"streams"`
	Packets []videoProbePacket `json:"packets"`
	Format  struct {
		FormatName string `json:"format_name"`
	} `json:"format"`
}

func readVideo(ctx context.Context, videoPath, ffmpeg, ffprobe string) (*videoInput, error) {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	probeCmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,avg_frame_rate,r_frame_rate",
		"-of", "json", videoPath,
	)
	probeOut, err := probeCmd.Output()
	if err != nil {
		return nil, commandError("ffprobe", err)
	}
	var probe probeResult
	if err := json.Unmarshal(probeOut, &probe); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}
	if len(probe.Streams) == 0 {
		return nil, fmt.Errorf("input has no video stream")
	}
	stream := probe.Streams[0]
	var codec videoCodec
	switch stream.CodecName {
	case "mpeg1video":
		codec = videoCodecMPEG1
	case "h264":
		codec = videoCodecH264
	case "vp9":
		codec = videoCodecVP9
	default:
		return nil, fmt.Errorf("input video codec is %q; this muxer requires mpeg1video, h264, or vp9", stream.CodecName)
	}

	// Reject a source whose average and nominal frame rates disagree when both
	// are available. IVF itself commonly reports avg_frame_rate as 0/0.
	if stream.AvgFrameRate != "" && stream.AvgFrameRate != "0/0" && stream.RFrameRate != "" && stream.RFrameRate != "0/0" {
		avgFrameRate, avgErr := parseRational(stream.AvgFrameRate)
		rFrameRate, rErr := parseRational(stream.RFrameRate)
		if avgErr == nil && rErr == nil &&
			avgFrameRate.Num*rFrameRate.Den != rFrameRate.Num*avgFrameRate.Den {
			return nil, fmt.Errorf("variable-frame-rate video input is not supported (avg_frame_rate=%s, r_frame_rate=%s)", stream.AvgFrameRate, stream.RFrameRate)
		}
	}

	// Spool the copied elementary stream to disk. VP9 is kept in IVF form:
	// CRI's VP9 @SFV packets carry the IVF file header (in the first packet)
	// and the 12-byte IVF frame headers (in every packet).
	spoolSuffix := "m1v"
	switch codec {
	case videoCodecH264:
		spoolSuffix = "264"
	case videoCodecVP9:
		spoolSuffix = "ivf"
	}
	spool, err := os.CreateTemp("", "usmmux-video-*."+spoolSuffix)
	if err != nil {
		return nil, fmt.Errorf("create video spool file: %w", err)
	}
	spoolPath := spool.Name()
	cleanup := func() {
		_ = spool.Close()
		_ = os.Remove(spoolPath)
	}

	args := []string{
		"-hide_banner", "-loglevel", "error", "-i", videoPath,
		"-map", "0:v:0", "-c:v", "copy", "-an", "-sn", "-dn",
	}
	switch codec {
	case videoCodecMPEG1:
		args = append(args, "-f", "mpeg1video", "pipe:1")
	case videoCodecH264:
		// USM stores each H.264 access unit in its own @SFV data chunk.
		// Convert MP4's length-prefixed NAL units to Annex B and insert AUD
		// NALs so the elementary stream can be split without re-encoding.
		args = append(args,
			"-bsf:v", "h264_mp4toannexb,h264_metadata=aud=insert",
			"-f", "h264", "pipe:1",
		)
	case videoCodecVP9:
		// The IVF muxer adds the file header and per-frame records expected by
		// CRI's VP9 stream packets. No VP9 re-encoding is performed.
		args = append(args, "-f", "ivf", "pipe:1")
	default:
		cleanup()
		return nil, fmt.Errorf("unsupported internal video codec %d", codec)
	}
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stdout = spool
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		if len(stderr.Bytes()) > 0 {
			return nil, fmt.Errorf("ffmpeg extraction failed: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil, fmt.Errorf("ffmpeg extraction failed: %w", err)
	}
	if err := spool.Sync(); err != nil {
		cleanup()
		return nil, fmt.Errorf("sync video spool: %w", err)
	}
	info, err := spool.Stat()
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("stat video spool: %w", err)
	}
	if info.Size() == 0 {
		cleanup()
		return nil, fmt.Errorf("FFmpeg extracted an empty video elementary stream")
	}
	streamSize := info.Size()

	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, fmt.Errorf("rewind video spool: %w", err)
	}

	var frames []videoFrame
	switch codec {
	case videoCodecMPEG1:
		frames, err = scanMPEG1Pictures(spool, streamSize)
	case videoCodecH264:
		frames, err = scanH264AccessUnits(spool, streamSize)
	case videoCodecVP9:
		// Probe the remuxed IVF file (not the original MP4/WebM container),
		// because these packet positions describe the IVF framing we retain.
		var ivfProbe probeResult
		ivfCmd := exec.CommandContext(ctx, ffprobe,
			"-v", "error", "-select_streams", "v:0",
			"-show_packets", "-show_streams", "-show_format",
			"-show_entries", "stream=codec_name,width,height,avg_frame_rate,r_frame_rate:format=format_name:packet=pos,size,flags",
			"-of", "json", spoolPath,
		)
		ivfOut, probeErr := ivfCmd.Output()
		if probeErr != nil {
			cleanup()
			return nil, commandError("ffprobe IVF", probeErr)
		}
		if err := json.Unmarshal(ivfOut, &ivfProbe); err != nil {
			cleanup()
			return nil, fmt.Errorf("parse ffprobe IVF output: %w", err)
		}
		if len(ivfProbe.Streams) == 0 || ivfProbe.Streams[0].CodecName != "vp9" {
			cleanup()
			return nil, fmt.Errorf("FFmpeg output is not a VP9 IVF stream")
		}
		if ivfProbe.Format.FormatName != "ivf" {
			cleanup()
			return nil, fmt.Errorf("FFmpeg output format is %q; want ivf", ivfProbe.Format.FormatName)
		}
		stream = ivfProbe.Streams[0]
		frames, err = scanIVFFrames(spool, streamSize, ivfProbe.Packets)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	if stream.Width <= 0 || stream.Height <= 0 {
		cleanup()
		return nil, fmt.Errorf("invalid video dimensions %dx%d", stream.Width, stream.Height)
	}
	rateText := stream.AvgFrameRate
	if rateText == "" || rateText == "0/0" {
		rateText = stream.RFrameRate
	}
	rate, err := parseRational(rateText)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("read video frame rate: %w", err)
	}

	return &videoInput{
		File: spool, TempPath: spoolPath, Codec: codec,
		Width: stream.Width, Height: stream.Height, Rate: rate,
		Frames: frames, Size: streamSize,
	}, nil
}

// scanIVFFrames converts FFprobe's IVF packet positions into file-backed USM
// packet descriptors. The first @SFV packet starts at byte zero so it carries
// the 32-byte IVF header plus the first IVF frame record. Later packets start at
// each packet's IVF position and therefore include that frame's 12-byte header.
// Concatenating all returned ranges reconstructs the original IVF file.
func scanIVFFrames(r io.ReaderAt, fileSize int64, packets []videoProbePacket) ([]videoFrame, error) {
	const ivfHeaderSize = 32
	const ivfFrameHeaderSize = 12

	if fileSize < ivfHeaderSize {
		return nil, fmt.Errorf("IVF file is too short: %d bytes", fileSize)
	}
	var header [ivfHeaderSize]byte
	if err := readAtFull(r, header[:], 0); err != nil {
		return nil, fmt.Errorf("read IVF header: %w", err)
	}
	if string(header[:4]) != "DKIF" {
		return nil, fmt.Errorf("invalid IVF signature: %q", header[:4])
	}
	headerSize := int64(binary.LittleEndian.Uint16(header[6:8]))
	if headerSize < ivfHeaderSize || headerSize > fileSize {
		return nil, fmt.Errorf("invalid IVF header size %d (file size %d)", headerSize, fileSize)
	}
	if !strings.HasPrefix(string(header[8:12]), "VP9") {
		return nil, fmt.Errorf("unsupported IVF fourcc %q (want VP9)", header[8:12])
	}
	if len(packets) == 0 {
		return nil, fmt.Errorf("IVF stream contains no video packets")
	}

	positions := make([]int64, len(packets))
	packetSizes := make([]int64, len(packets))
	for i, packet := range packets {
		pos, err := strconv.ParseInt(packet.Pos, 10, 64)
		if err != nil || pos < 0 {
			return nil, fmt.Errorf("invalid IVF packet %d position %q", i, packet.Pos)
		}
		packetSize, err := strconv.ParseInt(packet.Size, 10, 64)
		if err != nil || packetSize < 0 {
			return nil, fmt.Errorf("invalid IVF packet %d size %q", i, packet.Size)
		}
		if packetSize > int64(^uint32(0)) {
			return nil, fmt.Errorf("IVF packet %d is too large: %d bytes", i, packetSize)
		}
		if i == 0 && pos != headerSize {
			return nil, fmt.Errorf("first IVF packet starts at %d; header ends at %d", pos, headerSize)
		}
		if i > 0 && pos <= positions[i-1] {
			return nil, fmt.Errorf("IVF packet positions are not strictly increasing at packet %d", i)
		}
		if pos > fileSize-int64(ivfFrameHeaderSize) || packetSize > fileSize-pos-int64(ivfFrameHeaderSize) {
			return nil, fmt.Errorf("IVF packet %d extends beyond end of file", i)
		}

		var frameHeader [ivfFrameHeaderSize]byte
		if err := readAtFull(r, frameHeader[:], pos); err != nil {
			return nil, fmt.Errorf("read IVF frame header %d: %w", i, err)
		}
		declaredPacketSize := int64(binary.LittleEndian.Uint32(frameHeader[:4]))
		if declaredPacketSize != packetSize {
			return nil, fmt.Errorf("IVF packet %d size mismatch: header=%d ffprobe=%d", i, declaredPacketSize, packetSize)
		}

		positions[i] = pos
		packetSizes[i] = packetSize
	}

	frames := make([]videoFrame, len(packets))
	for i, packet := range packets {
		packetEnd := positions[i] + int64(ivfFrameHeaderSize) + packetSizes[i]
		if i+1 < len(packets) && packetEnd != positions[i+1] {
			return nil, fmt.Errorf("IVF packet %d ends at %d; next packet starts at %d", i, packetEnd, positions[i+1])
		}
		if i+1 == len(packets) && packetEnd != fileSize {
			return nil, fmt.Errorf("last IVF packet ends at %d; file ends at %d", packetEnd, fileSize)
		}

		offset := positions[i]
		if i == 0 {
			offset = 0 // Include the IVF file header in the first @SFV packet.
		}
		end := fileSize
		if i+1 < len(packets) {
			end = positions[i+1]
		}
		if end <= offset {
			return nil, fmt.Errorf("empty IVF packet %d: offset=%d end=%d", i, offset, end)
		}
		frames[i] = videoFrame{
			Offset: offset,
			Size:   end - offset,
			Key:    strings.Contains(packet.Flags, "K"),
		}
	}
	return frames, nil
}

// scanH264AccessUnits scans an Annex B H.264 stream whose access units are
// separated by AUD NAL units. readVideo inserts those AUDs with FFmpeg's
// h264_metadata bitstream filter, avoiding a partial in-house H.264 slice
// header parser. Only offsets, sizes and IDR flags are retained.
func scanH264AccessUnits(r io.Reader, size int64) ([]videoFrame, error) {
	if size <= 0 {
		return nil, fmt.Errorf("empty H.264 elementary stream")
	}

	reader := bufio.NewReaderSize(r, 256*1024)
	buf := make([]byte, 256*1024)
	frames := make([]videoFrame, 0, 1024)

	var pos int64
	var zeroRun int64
	var awaitingNALHeader bool
	var pendingPrefixStart int64
	var haveAccessUnit bool
	var currentStart int64
	var currentKey bool

	for {
		n, readErr := reader.Read(buf)
		for i := 0; i < n; i++ {
			b := buf[i]

			if awaitingNALHeader {
				if b&0x80 != 0 {
					return nil, fmt.Errorf("invalid H.264 NAL header at offset %d: forbidden_zero_bit is set", pos)
				}

				nalType := b & 0x1f
				switch nalType {
				case 5: // IDR picture; safe random-access point.
					currentKey = true
				case 9: // Access unit delimiter.
					if haveAccessUnit {
						if pendingPrefixStart <= currentStart {
							return nil, fmt.Errorf("invalid H.264 access-unit boundary at offset %d", pendingPrefixStart)
						}
						frames = append(frames, videoFrame{
							Offset: currentStart,
							Size:   pendingPrefixStart - currentStart,
							Key:    currentKey,
						})
						currentStart = pendingPrefixStart
						currentKey = false
					} else {
						// Keep any leading parameter sets or other prefix bytes
						// with the first access unit.
						currentStart = 0
						haveAccessUnit = true
					}
				}
				awaitingNALHeader = false
			}

			if b == 0 {
				zeroRun++
				pos++
				continue
			}
			if b == 1 && zeroRun >= 2 {
				// Include all leading_zero_8bits/trailing_zero_8bits with the
				// start code. This also handles both 3- and 4-byte prefixes.
				pendingPrefixStart = pos - zeroRun
				awaitingNALHeader = true
			}
			zeroRun = 0
			pos++
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("scan H.264 elementary stream: %w", readErr)
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}

	if pos != size {
		return nil, fmt.Errorf("H.264 spool size changed while scanning: expected %d bytes, read %d", size, pos)
	}
	if awaitingNALHeader {
		return nil, fmt.Errorf("truncated H.264 Annex B start code at end of stream")
	}
	if !haveAccessUnit {
		return nil, fmt.Errorf("could not find H.264 access-unit delimiters in extracted stream")
	}
	if size <= currentStart {
		return nil, fmt.Errorf("empty final H.264 access unit at offset %d", currentStart)
	}

	frames = append(frames, videoFrame{
		Offset: currentStart,
		Size:   size - currentStart,
		Key:    currentKey,
	})
	return frames, nil
}

// scanMPEG1Pictures scans an elementary stream with a fixed-size buffer and
// retains only picture offsets, lengths and I-picture flags. The first chunk
// starts at byte zero so sequence/GOP headers preceding picture zero remain
// attached to the first packet, matching the original splitter's behavior.
func scanMPEG1Pictures(r io.Reader, size int64) ([]videoFrame, error) {
	if size <= 0 {
		return nil, fmt.Errorf("empty MPEG-1 elementary stream")
	}
	reader := bufio.NewReaderSize(r, 256*1024)
	buf := make([]byte, 256*1024)
	frames := make([]videoFrame, 0, 1024)
	var pos int64
	var window uint32
	var currentStart int64
	var havePicture bool
	var currentKey bool
	var keyByteAt int64 = -1
	var haveCurrentKey bool
	var pendingPrefix int64 = -1

	for {
		n, readErr := reader.Read(buf)
		for i := 0; i < n; i++ {
			b := buf[i]
			if havePicture && pos == keyByteAt {
				currentKey = (b>>3)&0x07 == 1
				haveCurrentKey = true
			}

			window = (window << 8) | uint32(b)
			if pos >= 3 && window&0xffffff00 == 0x00000100 {
				code := byte(window)
				codePos := pos - 3

				switch code {
				case 0x00: // picture_start_code
					picturePos := codePos
					if havePicture {
						boundary := picturePos

						if pendingPrefix > currentStart &&
							pendingPrefix < picturePos {
							boundary = pendingPrefix
						}

						if !haveCurrentKey {
							return nil, fmt.Errorf(
								"truncated MPEG-1 picture header at offset %d",
								currentStart,
							)
						}
						if boundary <= currentStart {
							return nil, fmt.Errorf(
								"invalid MPEG-1 picture boundaries at offset %d",
								boundary,
							)
						}

						frames = append(frames, videoFrame{
							Offset: currentStart,
							Size:   boundary - currentStart,
							Key:    currentKey,
						})

						currentStart = boundary
					} else {
						havePicture = true
						currentStart = 0
					}

					pendingPrefix = -1
					currentKey = false
					haveCurrentKey = false
					keyByteAt = picturePos + 5

				case 0xB2, 0xB3, 0xB5, 0xB8:
					// User data, sequence header, extension, or GOP header.
					// Keep the earliest prefix associated with the next picture.
					if havePicture && pendingPrefix < 0 {
						pendingPrefix = codePos
					}
				}
			}
			pos++
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("scan MPEG-1 elementary stream: %w", readErr)
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}

	if pos != size {
		return nil, fmt.Errorf("MPEG-1 spool size changed while scanning: expected %d bytes, read %d", size, pos)
	}
	if !havePicture {
		return nil, fmt.Errorf("could not find MPEG-1 picture start codes in extracted stream")
	}
	if !haveCurrentKey {
		return nil, fmt.Errorf("truncated final MPEG-1 picture header at offset %d", currentStart)
	}
	if size <= currentStart {
		return nil, fmt.Errorf("empty final MPEG-1 picture at offset %d", currentStart)
	}
	frames = append(frames, videoFrame{Offset: currentStart, Size: size - currentStart, Key: currentKey})
	return frames, nil
}

func commandError(label string, err error) error {
	if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) > 0 {
		return fmt.Errorf("%s failed: %w: %s", label, err, strings.TrimSpace(string(exit.Stderr)))
	}
	return fmt.Errorf("%s failed: %w", label, err)
}

func rationalToFloat(r Rational) float64 {
	if r.Den == 0 {
		return 0
	}
	return float64(r.Num) / float64(r.Den)
}
