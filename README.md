# usm-muxer

An experimental Go muxer for **MPEG-1 Video + CRI ADX** USM files.

It accepts:

- An MP4 whose first video stream is MPEG-1 Video (`mpeg1video`).
- A standard, unencrypted ADX type-3 audio file (18-byte blocks, 4 bits/sample, mono or stereo).

It does not decode or re-encode either media stream. FFmpeg/FFprobe are used only to inspect the MP4 and stream-copy its MPEG-1 video into a temporary elementary-stream file. ADX parsing, CRI `@UTF` serialization, USM chunk creation, metadata, seek records, and interleaving are implemented in Go using the standard library.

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
- MPEG-1 picture splitting with sequence, GOP, extension, and user-data prefix handling.
- A `VIDEO_SEEKINFO` index containing entries for I-pictures.
- A minimal Sofdec `TMPGEXS`/`IDCPREC` MPEG user-data compatibility record.
- ADX header carried as the first audio data packet, followed by untouched compressed ADX blocks.
- ADX EOF termination: existing 18-byte EOF frames are preserved; inputs without one receive a generated terminator.
- Audio/video chunks interleaved on a 3 kHz clock.
- `0x800`-byte CRID header sector and `0x20`-byte media-chunk alignment.
- Temporary-file output followed by rename, so a failed mux does not leave a partially written destination.
- File-backed media handling: MPEG-1 is spooled to a temporary `.m1v` file, ADX frames are read from the original `.adx`, and media chunks are copied to the output with bounded-size buffers.
- Two-pass layout: the first pass scans picture boundaries and calculates packet sizes/seek offsets; the second pass writes chunks directly to the output file.

## Implementation details and compatibility findings

### MPEG-1 video

The MPEG-1 scanner recognizes picture start codes and tracks relevant prefixes:

- `0xB2`: user data
- `0xB3`: sequence header
- `0xB5`: extension
- `0xB8`: GOP header

When a prefix occurs between pictures, it is associated with the next picture packet rather than being detached from the following picture. This preserves the ordering and association of MPEG headers and metadata when splitting the elementary stream into USM video chunks.

The muxer also emits a compact Sofdec `TMPGEXS`/`IDCPREC` user-data record. This is a targeted compatibility measure, not a general MPEG bitstream patcher or codec conversion.

### CRI @UTF and seek metadata

`@UTF` unique-column values must be serialized in **row-major order**: each row contains its unique values in column order. Shared-column descriptors and values are serialized separately.

Seek metadata requires particular care. `VIDEO_SEEKINFO` entries contain different absolute `ofs_byte` values, so the metadata sizing pass uses distinct placeholder offsets before packing the `@UTF` table. The actual offsets are patched after the final media layout is calculated.

Using identical placeholders can cause the serializer to classify `ofs_byte` as a shared value instead of a per-row value, resulting in an incorrect table layout.

The metadata layout includes the type-3 `@SFV` metadata chunk and its metadata-end section. The corresponding video header metadata size accounts for the packed metadata chunk.

### ADX termination

ADX input validation checks that the available payload can contain all frames required by the declared sample count.

After the sample payload, the reader accepts either:

- No additional data, in which case an 18-byte EOF frame is generated.
- An existing 18-byte EOF frame, which is preserved after checking its marker.

Other trailing data is rejected rather than silently copied or discarded.

The EOF frame is emitted as a final `@SFA` chunk with a timestamp calculated from the total audio sample count and sample rate.

### Stream and directory metadata

The current metadata layout includes the following compatibility details:

- `fmtver = 0` in the global, video, and audio CRID directory records.
- `mpeg_codec = 1` and `mpeg_dcprec = 8` in `VIDEO_HDRINFO`.
- `num_channels` is encoded as an 8-bit field in `AUDIO_HDRINFO`.

These layouts are based on observations from existing USM files and interoperability testing.

## Limitations

- Video input must probe as `mpeg1video`; MPEG-2, MPEG-4 Visual, H.264, etc. are rejected.
- ADX input must be ordinary, unencrypted type 3 with 18-byte blocks and 4 bits/sample. Only mono and stereo are supported.
- No USM encryption, alpha, subtitles, HCA, additional tracks, or alternate codec layouts.
- Video is treated as constant-frame-rate. The current VFR check compares FFprobe's average and nominal frame rates; unusual but valid stream time bases may need special handling.
- Elementary-stream pictures are assigned timestamps from picture order. MPEG-1 streams with complex B-picture/reordering behavior need validation against target playback software.
- Directory buffer and bitrate values are estimates.
- The current CRID metadata uses signed 32-bit size fields, so output is limited to less than 2 GiB.
- ADX EOF handling currently recognizes the expected 18-byte terminator using its four-byte marker. Other trailing-data layouts are unsupported.
- The muxer retains packet descriptors (picture offsets, sizes, keyframe flags, and ADX packet ranges) plus small metadata tables in memory. It does **not** retain the compressed video/audio payloads or complete generated media chunks. Memory therefore scales with packet count and metadata, not total media byte size; the MPEG-1 spool and final USM consume disk space instead.
- MPEG-1 extraction currently requires temporary disk space approximately equal to the extracted video elementary stream, in addition to the final USM output.

## Validation

Run the synthetic end-to-end test (requires FFmpeg with MPEG-1 and ADX encoders):

```sh
./scripts/integration-test.sh
```

The test creates an MPEG-1-in-MP4 input and an ADX input, muxes them, checks that FFprobe recognizes both tracks, then compares decoded video pixels and audio PCM from the original inputs and resulting USM.

This validates FFmpeg-demuxer interoperability for that test case; it does **not** establish compatibility with every CRIWARE runtime or game.

A generated USM has also been confirmed to play its video in a target game. This is an initial real-runtime compatibility result, not a guarantee that every game will accept the same metadata, timestamps, or codec layout. Audio playback and broader runtime compatibility should be validated separately.

## Format references

- [FFmpeg USM demuxer](https://ffmpeg.org/doxygen/trunk/usmdec_8c_source.html)
- [WannaCRI](https://github.com/donmai-me/WannaCRI) (USM writer and CRI `@UTF` implementation)
- [VGMstream CRI UTF parser](https://github.com/vgmstream/vgmstream/blob/master/src/util/cri_utf.c)
- [USM chunk/UTF reverse-engineering notes](https://manalogues.com/posts/2024/02/28)