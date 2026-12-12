# usm-muxer

An experimental Go muxer for **MPEG-1 Video + CRI ADX** USM files.

It accepts:

- an MP4 whose first video stream is MPEG-1 Video (`mpeg1video`);
- a standard, unencrypted ADX type-3 audio file (18-byte blocks, 4 bits/sample, mono or stereo).

It does not decode or re-encode either stream. FFmpeg/FFprobe are used only to inspect the MP4 and stream-copy its MPEG-1 video into a temporary elementary-stream file. ADX parsing, CRI `@UTF` serialization, USM chunk creation, metadata, seek records, and interleaving are implemented in Go using the standard library.

## Build

```sh
go build -o usmmux ./cmd/usmmux
```

Requirements: Go 1.22+ and `ffmpeg`/`ffprobe` available in `PATH`.

## Usage

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm
```

Override executable paths with `-ffmpeg` and `-ffprobe`.

## Current implementation

- One MPEG-1 video stream (`@SFV`) and one ADX audio stream (`@SFA`).
- CRID directory with global, video, and audio `CRIUSF_DIR_STREAM` records.
- `VIDEO_HDRINFO` and `AUDIO_HDRINFO` stream-header tables.
- MPEG-1 picture splitting and a basic `VIDEO_SEEKINFO` index for I-pictures.
- ADX header carried as the first audio data packet, followed by untouched compressed ADX blocks.
- Audio/video chunks interleaved on a 3 kHz clock.
- `0x800`-byte CRID header sector and `0x20`-byte media-chunk alignment.
- Temporary-file output followed by rename, so a failed mux does not leave a partially written destination.
- File-backed media handling: MPEG-1 is spooled to a temporary `.m1v` file, ADX frames are read from the original `.adx`, and media chunks are copied to the output with bounded-size buffers.
- Two-pass layout: the first pass scans picture boundaries and calculates packet sizes/seek offsets; the second pass writes chunks directly to the output file.

## Limitations

- Video input must probe as `mpeg1video`; MPEG-2, MPEG-4 Visual, H.264, etc. are rejected.
- ADX input must be ordinary, unencrypted type 3 with 18-byte blocks and 4 bits/sample. Only mono and stereo are supported.
- No USM encryption, alpha, subtitles, HCA, additional tracks, or alternate codec layouts.
- Video is treated as constant-frame-rate. The current VFR check compares FFprobe's average and nominal frame rates; unusual but valid stream time bases may need special handling.
- Elementary-stream pictures are assigned timestamps from picture order. MPEG-1 streams with complex B-picture/reordering behavior need validation against target playback software.
- Directory buffer and bitrate values are estimates. The current CRID metadata uses signed 32-bit size fields, so output is limited to less than 2 GiB.
- The muxer retains packet descriptors (picture offsets, sizes, keyframe flags, and ADX packet ranges) plus small metadata tables in memory. It does **not** retain the compressed video/audio payloads or complete generated media chunks. Memory therefore scales with packet count and metadata, not total media byte size; the MPEG-1 spool and final USM consume disk space instead.
- MPEG-1 extraction currently requires temporary disk space approximately equal to the extracted video elementary stream, in addition to the final USM output.

## Validation

Run the synthetic end-to-end test (requires FFmpeg with MPEG-1 and ADX encoders):

```sh
./scripts/integration-test.sh
```

The test creates an MPEG-1-in-MP4 input and an ADX input, muxes them, checks that FFprobe recognizes both tracks, then compares decoded video pixels and audio PCM from the original inputs and resulting USM. This validates FFmpeg-demuxer interoperability for that test case; it does **not** establish compatibility with every CRIWARE runtime or game. Real USM sample and target-runtime comparison is still needed, particularly for metadata conventions and timestamp behavior.

## Format references

- [FFmpeg USM demuxer](https://ffmpeg.org/doxygen/trunk/usmdec_8c_source.html)
- [WannaCRI](https://github.com/donmai-me/WannaCRI) (USM writer and CRI `@UTF` implementation)
- [VGMstream CRI UTF parser](https://github.com/vgmstream/vgmstream/blob/master/src/util/cri_utf.c)
- [USM chunk/UTF reverse-engineering notes](https://manalogues.com/posts/2024/02/28)

## Recent fix

Seek-index sizing now uses distinct placeholder offsets during the metadata sizing pass. This keeps the `@UTF` shared/per-row column layout stable when absolute `ofs_byte` values are patched in. The integration test forces frequent MPEG-1 I-pictures to exercise multi-record seek metadata.
