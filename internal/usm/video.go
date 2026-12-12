package usm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type videoInput struct {
	Width  int
	Height int
	Rate   Rational
	Frames [][]byte
	Keys   []bool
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

	// Stream-copy the already encoded MPEG-1 video into an elementary stream.
	// No video decoding or re-encoding occurs here.
	cmd := exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error", "-i", mp4Path,
		"-map", "0:v:0", "-c:v", "copy", "-an", "-sn", "-dn",
		"-f", "mpeg1video", "pipe:1",
	)
	data, err := cmd.Output()
	if err != nil {
		return nil, commandError("ffmpeg extraction", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("FFmpeg extracted an empty MPEG-1 elementary stream")
	}
	frames, keys := splitMPEG1Pictures(data)
	if len(frames) == 0 {
		return nil, fmt.Errorf("could not find MPEG-1 picture start codes in extracted stream")
	}
	return &videoInput{
		Width: stream.Width, Height: stream.Height, Rate: rate,
		Frames: frames, Keys: keys,
	}, nil
}

func splitMPEG1Pictures(data []byte) ([][]byte, []bool) {
	var starts []int
	for i := 0; i+4 <= len(data); {
		j := bytes.Index(data[i:], []byte{0x00, 0x00, 0x01, 0x00})
		if j < 0 {
			break
		}
		pos := i + j
		starts = append(starts, pos)
		i = pos + 4
	}
	if len(starts) == 0 {
		return nil, nil
	}
	frames := make([][]byte, 0, len(starts))
	keys := make([]bool, 0, len(starts))
	for i, pos := range starts {
		start := 0
		if i > 0 {
			start = pos
		}
		end := len(data)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		if end <= start {
			continue
		}
		frames = append(frames, data[start:end])
		// picture_coding_type is the three bits immediately after temporal_reference.
		key := false
		if pos+6 <= len(data) {
			key = (data[pos+5]>>3)&0x07 == 1
		}
		keys = append(keys, key)
	}
	return frames, keys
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
