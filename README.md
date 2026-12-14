# usm-muxer

An experimental Go implementation of a CRI USM muxer and decryptor.

The muxer combines **MPEG-1 Video, H.264/AVC, or VP9** with **CRI ADX audio** into a USM file. It supports optional CRI-compatible packet encryption and can decrypt supported encrypted USM files.

Designed for format research and interoperability testing. Successful demuxing by FFmpeg does not guarantee compatibility with every CRIWARE runtime or game.

## Features

- Mux MPEG-1 Video, H.264/AVC, or VP9 with ADX audio.
- Stream-copy video and audio without re-encoding.
- Preserve VP9 IVF framing inside USM video chunks.
- Generate USM headers, metadata, and video seek information.
- Interleave video and audio packets using a 3 kHz timestamp clock.
- Optional CRI-compatible video and audio packet encryption.
- Decrypt supported encrypted USM files.
- Preserve HCA audio during decryption without modifying its payload.
- File-backed media processing with bounded memory usage.
- Go package API for muxing and decryption.

## Requirements

- Go 1.22 or newer.
- FFmpeg and FFprobe in `PATH`.
- FFmpeg build with:
  - `h264_mp4toannexb` and `h264_metadata` bitstream filters for H.264 input.
  - IVF muxer support for VP9 input.

## Build

```sh
go build -o usmmux ./cmd/usmmux
go build -o usmdec ./cmd/usmdec
```

## Usage

### Muxing

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm
```

Enable encryption by supplying a shared key:

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm \
    -key 0x123456789ABCDEF0
```

Decimal and hexadecimal keys are supported. Only the lower 56 bits participate in key derivation. Omitting the key or specifying `0` disables encryption.

FFmpeg executable paths can be overridden using `-ffmpeg` and `-ffprobe`.

### Decryption

```sh
./usmdec -i encrypted.usm -o decrypted.usm \
    -key 0x123456789ABCDEF0
```

The same shared key used for encryption is required.

The decryptor preserves the original USM structure and processes supported video and ADX audio payloads. HCA audio is detected and left unchanged because its encryption scheme is not implemented.

## Supported Formats

| Component | Support |
| --- | --- |
| Video | MPEG-1 Video, H.264/AVC, VP9 |
| Video container | MP4 |
| VP9 intermediate format | IVF |
| Audio | ADX type 3 |
| ADX block size | 18 bytes |
| ADX sample depth | 4 bits |
| Audio channels | Mono and stereo |
| Video processing | Stream-copy |
| Audio processing | Compressed frame-copy |
| Video seek information | MPEG-1 I-pictures, H.264 IDR access units, VP9 keyframes |
| Encryption | CRI-compatible packet transform |
| Decryption | Supported USM video and ADX audio |

## Limitations

- Only one video stream and one ADX audio stream are supported.
- Video input must use MPEG-1 Video, H.264/AVC, or VP9.
- Video input must be an MP4 container.
- Video must be constant-frame-rate (CFR).
- Original video PTS/DTS timestamps are not preserved. Timestamps are regenerated from frame order and the probed frame rate.
- Streams with B-pictures or other frame reordering require additional playback validation.
- H.264 packetization relies on FFmpeg-generated Annex B start codes and AUDs.
- VP9 packetization relies on FFmpeg's IVF muxer and preserves IVF framing inside USM video chunks.
- ADX input must be unencrypted version 3, with flags set to zero and the supported 18-byte block format.
- Alternate ADX versions, encrypted ADX, loop metadata, and HCA muxing are unsupported.
- HCA decryption is not implemented.
- The decryptor does not support other CRI encryption schemes.
- Output is limited to less than 2 GiB by the current CRID size fields.
- Memory usage grows with the number of video access units, audio packets, and metadata entries.

## Go API

The muxer is available through `usm.MuxFiles`:

```go
stats, err := usm.MuxFiles(videoPath, audioPath, outputPath, usm.Config{
    FFmpeg:        "ffmpeg",
    FFprobe:       "ffprobe",
    EncryptionKey: 0x123456789ABCDEF0,
})
if err != nil {
    return err
}
```

The returned `Stats` contains output size, video dimensions, frame rate, frame count, and audio stream information.

Decrypt an existing USM using `usm.DecryptFile`:

```go
if err := usm.DecryptFile(inputPath, outputPath, key); err != nil {
    return err
}
```

## Validation

Run the test suite and static checks:

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Run the synthetic integration test:

```sh
./scripts/integration-test.sh
```

The integration test requires FFmpeg with MPEG-1 and ADX encoders. It checks MPEG-1 muxing and FFmpeg demuxer interoperability by comparing decoded audio and video.

H.264 and VP9 support have additional codec-specific handling and should undergo independent playback validation.

A generated MPEG-1 USM has been confirmed to play video in one target game. This does not establish compatibility with other games or guarantee audio playback.

## References

- [FFmpeg USM demuxer](https://ffmpeg.org/doxygen/trunk/usmdec_8c_source.html)
- [WannaCRI](https://github.com/donmai-me/WannaCRI)
- [VGMstream CRI UTF parser](https://github.com/vgmstream/vgmstream/blob/master/src/util/cri_utf.c)
- [USM reverse-engineering notes](https://manalogues.com/posts/2024/02/28)
