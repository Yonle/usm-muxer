package usm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	Width    int
	Height   int
	Rate     Rational
	Frames   []videoFrame
	Size     int64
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

type probeResult struct {
	Streams []struct {
		CodecName    string `json:"codec_name"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		AvgFrameRate string `json:"avg_frame_rate"`
		RFrameRate   string `json:"r_frame_rate"`
	} `json:"streams"`
}

func readVideo(ctx context.Context, mp4Path, ffmpeg, ffprobe string) (*videoInput, error) {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	probeCmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,avg_frame_rate,r_frame_rate",
		"-of", "json", mp4Path,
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
		return nil, fmt.Errorf("MP4 has no video stream")
	}
	stream := probe.Streams[0]
	if stream.CodecName != "mpeg1video" {
		return nil, fmt.Errorf("input video codec is %q; this muxer requires mpeg1video", stream.CodecName)
	}
	if stream.Width <= 0 || stream.Height <= 0 {
		return nil, fmt.Errorf("invalid MPEG-1 dimensions %dx%d", stream.Width, stream.Height)
	}
	rateText := stream.AvgFrameRate
	if rateText == "" || rateText == "0/0" {
		rateText = stream.RFrameRate
	}
	rate, err := parseRational(rateText)
	if err != nil {
		return nil, fmt.Errorf("read MPEG-1 frame rate: %w", err)
	}
	if stream.AvgFrameRate != "" && stream.AvgFrameRate != "0/0" && stream.RFrameRate != "" && stream.RFrameRate != "0/0" {
		rFrameRate, parseErr := parseRational(stream.RFrameRate)
		if parseErr == nil && rate.Num*rFrameRate.Den != rFrameRate.Num*rate.Den {
			return nil, fmt.Errorf("variable-frame-rate MPEG-1 input is not supported (avg_frame_rate=%s, r_frame_rate=%s)", stream.AvgFrameRate, stream.RFrameRate)
		}
	}

	// Spool the copied elementary stream to disk. This avoids buffering the
	// complete video in cmd.Output() and lets the muxer seek to one picture at
	// a time during its output pass.
	spool, err := os.CreateTemp("", "usmmux-video-*.m1v")
	if err != nil {
		return nil, fmt.Errorf("create MPEG-1 spool file: %w", err)
	}
	spoolPath := spool.Name()
	cleanup := func() {
		_ = spool.Close()
		_ = os.Remove(spoolPath)
	}

	cmd := exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error", "-i", mp4Path,
		"-map", "0:v:0", "-c:v", "copy", "-an", "-sn", "-dn",
		"-f", "mpeg1video", "pipe:1",
	)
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
		return nil, fmt.Errorf("sync MPEG-1 spool: %w", err)
	}
	info, err := spool.Stat()
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("stat MPEG-1 spool: %w", err)
	}
	if info.Size() == 0 {
		cleanup()
		return nil, fmt.Errorf("FFmpeg extracted an empty MPEG-1 elementary stream")
	}
	patchedSize := info.Size()

	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, fmt.Errorf("rewind patched MPEG-1 spool: %w", err)
	}

	frames, err := scanMPEG1Pictures(spool, patchedSize)
	if err != nil {
		cleanup()
		return nil, err
	}

	return &videoInput{
		File: spool, TempPath: spoolPath,
		Width: stream.Width, Height: stream.Height, Rate: rate,
		Frames: frames, Size: patchedSize,
	}, nil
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
