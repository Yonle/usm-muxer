package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/Yonle/usm-muxer/internal/usm"
)

func main() {
	var (
		videoPath     = flag.String("video", "", "input MP4 or WebM containing MPEG-1 Video, H.264/AVC, or VP9")
		audioPath     = flag.String("audio", "", "input ADX audio file")
		outputPath    = flag.String("o", "output.usm", "output USM path")
		ffmpegPath    = flag.String("ffmpeg", "ffmpeg", "FFmpeg executable")
		ffprobePath   = flag.String("ffprobe", "ffprobe", "FFprobe executable")
		encryptionKey = flag.Uint64("key", 0, "optional shared USM encryption key (decimal or 0x-prefixed hexadecimal; 0 disables encryption)")
	)
	flag.Parse()

	if *videoPath == "" || *audioPath == "" {
		flag.Usage()
		os.Exit(2)
	}

	if *encryptionKey&0xFF00000000000000 != 0 {
		log.Printf("warning: only the lower 56 bits of the encryption key are used")
	}

	cfg := usm.Config{
		FFmpeg:        *ffmpegPath,
		FFprobe:       *ffprobePath,
		EncryptionKey: *encryptionKey,
	}
	stats, err := usm.MuxFiles(*videoPath, *audioPath, *outputPath, cfg)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("wrote %s (%d bytes)\n", *outputPath, stats.FileSize)
	fmt.Printf("video: %dx%d, %s fps, %d pictures, %d bytes\n", stats.Width, stats.Height, stats.FrameRate, stats.VideoFrames, stats.VideoBytes)
	fmt.Printf("audio: ADX %d Hz, %d channels, %d samples, %d bytes\n", stats.SampleRate, stats.Channels, stats.AudioSamples, stats.AudioBytes)
	if *encryptionKey != 0 {
		fmt.Println("encryption: enabled")
	} else {
		fmt.Println("encryption: disabled")
	}
}
