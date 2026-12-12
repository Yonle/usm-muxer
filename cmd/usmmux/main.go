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
		videoPath   = flag.String("video", "", "input MP4 containing MPEG-1 Video")
		audioPath   = flag.String("audio", "", "input ADX audio file")
		outputPath  = flag.String("o", "output.usm", "output USM path")
		ffmpegPath  = flag.String("ffmpeg", "ffmpeg", "FFmpeg executable")
		ffprobePath = flag.String("ffprobe", "ffprobe", "FFprobe executable")
	)
	flag.Parse()

	if *videoPath == "" || *audioPath == "" {
		flag.Usage()
		os.Exit(2)
	}

	cfg := usm.Config{
		FFmpeg:  *ffmpegPath,
		FFprobe: *ffprobePath,
	}
	stats, err := usm.MuxFiles(*videoPath, *audioPath, *outputPath, cfg)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("wrote %s (%d bytes)\n", *outputPath, stats.FileSize)
	fmt.Printf("video: %dx%d, %s fps, %d pictures, %d bytes\n", stats.Width, stats.Height, stats.FrameRate, stats.VideoFrames, stats.VideoBytes)
	fmt.Printf("audio: ADX %d Hz, %d channels, %d samples, %d bytes\n", stats.SampleRate, stats.Channels, stats.AudioSamples, stats.AudioBytes)
}
