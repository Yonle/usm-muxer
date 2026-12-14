package usm

import (
	"fmt"
	"math/big"
	"strings"
)

type videoCodec int8

const (
	videoCodecMPEG1 videoCodec = 1
	videoCodecH264  videoCodec = 5
	videoCodecVP9   videoCodec = 9
)

const (
	sectorSize      = 0x800
	chunkHeaderSize = 0x20
	payloadOffset   = 0x18
	videoStreamID   = 0x40534656 // @SFV
	audioStreamID   = 0x40534641 // @SFA
	usmClock        = 3000
	adxBlockSamples = 32
	adxTypeStandard = 3
	adxFrameSize    = 18
)

type Config struct {
	FFmpeg  string
	FFprobe string

	// EncryptionKey enables CRI USM packet encryption when non-zero. Only
	// the lower 56 bits are used, matching usmbreak's key derivation.
	EncryptionKey uint64
}

type Stats struct {
	FileSize     int64
	Width        int
	Height       int
	FrameRate    string
	VideoFrames  int
	VideoBytes   int64
	SampleRate   int
	Channels     int
	AudioSamples int
	AudioBytes   int64
}

type Rational struct {
	Num int64
	Den int64
}

func (r Rational) String() string {
	if r.Den == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%d/%d", r.Num, r.Den)
}

func (r Rational) valid() bool { return r.Num > 0 && r.Den > 0 }

func (r Rational) frameTime(frame int) uint32 {
	if !r.valid() || frame <= 0 {
		return 0
	}
	// Video media timestamps in USM are represented on a 3 kHz clock.
	v := new(big.Rat).SetFrac(big.NewInt(int64(frame)*usmClock*r.Den), big.NewInt(r.Num))
	f, _ := v.Float64()
	if f < 0 {
		return 0
	}
	return uint32(f + 0.5)
}

func (r Rational) frameRateField() uint32 {
	if !r.valid() {
		return 3000
	}
	v := float64(r.Num) / float64(r.Den) * 100
	if v < 1 {
		return 3000
	}
	return uint32(v + 0.5)
}

func parseRational(s string) (Rational, error) {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 2 {
		return Rational{}, fmt.Errorf("invalid frame rate %q", s)
	}
	var r Rational
	if _, err := fmt.Sscan(parts[0], &r.Num); err != nil {
		return Rational{}, err
	}
	if _, err := fmt.Sscan(parts[1], &r.Den); err != nil {
		return Rational{}, err
	}
	if !r.valid() {
		return Rational{}, fmt.Errorf("invalid frame rate %q", s)
	}
	return r, nil
}
