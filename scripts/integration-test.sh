#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

command -v ffmpeg >/dev/null
command -v ffprobe >/dev/null

# MPEG-1 video stored in an MP4 container, plus a standard ADX file.
ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i 'testsrc=size=320x240:rate=30' -t 1 \
  -c:v mpeg1video -g 3 -q:v 5 -an "$tmp/input.mp4"
ffmpeg -y -hide_banner -loglevel error \
  -f lavfi -i 'sine=frequency=440:sample_rate=48000:duration=1' -ac 2 \
  -c:a adpcm_adx "$tmp/input.adx"

go -C "$root" run ./cmd/usmmux \
  -video "$tmp/input.mp4" -audio "$tmp/input.adx" -o "$tmp/output.usm"

ffprobe -v error -show_entries stream=codec_name,width,height,sample_rate,channels,duration \
  -of default=noprint_wrappers=1 "$tmp/output.usm" > "$tmp/probe.txt"
grep -q '^codec_name=adpcm_adx$' "$tmp/probe.txt"
grep -q '^codec_name=mpeg1video$' "$tmp/probe.txt"
grep -q '^width=320$' "$tmp/probe.txt"
grep -q '^height=240$' "$tmp/probe.txt"
grep -q '^sample_rate=48000$' "$tmp/probe.txt"
grep -q '^channels=2$' "$tmp/probe.txt"

# Decode both inputs and outputs and compare the decoded PCM/pixel data.
ffmpeg -y -hide_banner -loglevel error -i "$tmp/input.mp4" -map 0:v:0 \
  -fps_mode passthrough -f rawvideo -pix_fmt yuv420p "$tmp/input.yuv"
ffmpeg -y -hide_banner -loglevel error -i "$tmp/output.usm" -map 0:v:0 \
  -fps_mode passthrough -f rawvideo -pix_fmt yuv420p "$tmp/output.yuv"
cmp "$tmp/input.yuv" "$tmp/output.yuv"

ffmpeg -y -hide_banner -loglevel error -i "$tmp/input.adx" -map 0:a:0 \
  -f s16le "$tmp/input.pcm"
ffmpeg -y -hide_banner -loglevel error -i "$tmp/output.usm" -map 0:a:0 \
  -f s16le "$tmp/output.pcm"
cmp "$tmp/input.pcm" "$tmp/output.pcm"

echo 'USM integration test passed: FFprobe recognizes both tracks and decoded media is byte-identical.'
