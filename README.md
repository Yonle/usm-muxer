# usm-muxer

An experimental Go implementation of a CRI USM muxer and packet decryptor.

The muxer combines **MPEG-1 Video or H.264/AVC** with **CRI ADX audio** into a USM file. The decryptor reverses the supported CRI USM packet-encryption transform without demuxing or decoding the media.

The project is intended for format research and interoperability testing. A file that FFmpeg can demux is not automatically guaranteed to work in every CRIWARE runtime or game.

## Features at a glance

| Area | Current support |
| --- | --- |
| Video input | MP4 with MPEG-1 Video (`mpeg1video`) or H.264/AVC (`h264`) as its first video stream |
| Audio input | Standard, unencrypted ADX type 3; 18-byte blocks; 4 bits/sample; mono or stereo |
| Video processing | Stream-copy only; no video decoding or re-encoding |
| Audio processing | ADX frames are copied as compressed data; no audio decoding or re-encoding |
| Output streams | One video stream (`@SFV`) and one ADX audio stream (`@SFA`) |
| Seek metadata | MPEG-1 I-picture and H.264 IDR access-unit entries in `VIDEO_SEEKINFO` |
| Encryption | Optional CRI-compatible packet encryption using a shared key |
| Decryption | Standalone `usmdec` command and `usm.DecryptFile` API |
| Memory use | Media payloads are file-backed and copied with bounded-size buffers |

## Requirements

- Go 1.22 or newer.
- `ffmpeg` and `ffprobe` available in `PATH`.
- For H.264 input, an FFmpeg build containing the `h264_mp4toannexb` and `h264_metadata` bitstream filters.

The ADX parser, USM chunk writer, CRI `@UTF` serializer, metadata generation, packet indexing, interleaving, and packet encryption/decryption are implemented in Go using the standard library.

## Build

Build both command-line programs from the repository root:

```sh
go build -o usmmux ./cmd/usmmux
go build -o usmdec ./cmd/usmdec
```

## Usage

### Mux video and ADX audio

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm
```

The muxer selects the first video stream in the MP4. Its codec must be `mpeg1video` or `h264`. The audio input must be a supported ADX file.

FFmpeg and FFprobe executable paths can be overridden with `-ffmpeg` and `-ffprobe`.

### Write an encrypted USM

Pass a shared key with `-key`. Decimal and `0x`-prefixed hexadecimal values are accepted:

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm -key 0x123456789ABCDEF0
```

A missing key or `-key 0` leaves the media payloads unencrypted. Only the lower 56 bits of the supplied 64-bit value participate in key derivation; the CLI warns when higher bits are set.

### Decrypt an encrypted USM

Use the same shared key:

```sh
./usmdec -i encrypted.usm -o decrypted.usm -key 0x123456789ABCDEF0
```

`usmdec` does not invoke FFmpeg. It copies the USM structure and decrypts the supported video and ADX audio packet payloads in place in the output stream. HCA audio is detected and left untouched; its separate encryption scheme is not implemented here.

## Muxer behavior

### Video extraction and packetization

The muxer probes the first video stream with FFprobe, then asks FFmpeg to stream-copy that stream into a temporary elementary-stream file. It does not decode or re-encode the video.

- **MPEG-1 Video:** FFmpeg writes an MPEG-1 elementary stream. The Go scanner identifies `picture_start_code` boundaries and records each picture's byte offset, size, and I-picture flag.
- **H.264/AVC:** FFmpeg applies `h264_mp4toannexb,h264_metadata=aud=insert` while stream-copying. This converts MP4's length-prefixed AVC NAL units to Annex B start-code framing and inserts access-unit delimiters (AUDs). The Go scanner uses those AUD NAL units to split the stream into access units and marks an access unit as a random-access point when it contains an IDR NAL unit (NAL type 5).

The H.264 scanner does not parse slice headers or decode pictures. It depends on the AUDs inserted during extraction. Leading parameter sets and other bytes before the first AUD are retained with the first access unit.

For MPEG-1, the scanner tracks these start codes when assigning prefix data to picture packets:

- `0xB2`: user data
- `0xB3`: sequence header
- `0xB5`: extension
- `0xB8`: GOP header

Prefix data found between pictures is kept with the following picture rather than emitted as a separate packet. Existing user-data bytes are preserved as part of the elementary stream; the muxer does not inject an additional Sofdec compatibility user-data record.

Only packet descriptors are retained in memory. The compressed elementary stream remains in a temporary file and each packet is read from that file when written to the USM.

### Frame rates and timestamps

The muxer treats video as constant-frame-rate. It prefers FFprobe's `avg_frame_rate`, falling back to `r_frame_rate` when the average is unavailable. When both values are present, a mismatch is rejected as unsupported variable-frame-rate input.

USM video timestamps are generated from picture/access-unit order and the probed frame-rate rational on a 3 kHz clock. Source packet PTS/DTS values are not preserved. Consequently, streams with picture reordering—especially streams containing B-pictures—need validation against the target playback software.

The video chunk frame-rate field is derived from the frame rate. `VIDEO_HDRINFO` stores MPEG-1 frame rate as a numerator over 1000; for H.264 it retains the probed numerator and denominator (for example, `30000/1001`).

### ADX input and packetization

The muxer accepts ordinary, unencrypted ADX version 3 with flags set to zero. The supported format has:

- ADX encoding type 3.
- 18-byte blocks with 4 bits per sample.
- One or two channels.
- A positive sample rate and declared sample count.

The parser reads and retains the ADX header, but leaves the compressed sample payload on disk. It checks that the file contains enough complete channel-block groups for the declared sample count. ADX frames are grouped into packets at boundaries approximating 1/30-second intervals; their timestamps are calculated from the number of samples and the sample rate.

The ADX header is written as the first `@SFA` stream-data packet. The separate `AUDIO_HDRINFO` metadata page identifies the audio codec as ADX (`audio_codec = 2`). The compressed ADX frames themselves are copied without decoding or recompression.

After the declared sample payload, the input may contain either no trailing bytes or one 18-byte EOF frame. If absent, the muxer generates the expected terminator. If present, it checks the four-byte EOF marker and preserves the original frame. Other trailing-data layouts are rejected. The EOF packet timestamp is calculated from the declared total sample count.

### USM layout and metadata

The muxer writes:

- A `0x800`-byte CRID directory sector containing global, video, and audio `CRIUSF_DIR_STREAM` records.
- `VIDEO_HDRINFO` and `AUDIO_HDRINFO` stream-header tables.
- A `VIDEO_SEEKINFO` metadata table when at least one random-access picture/access unit is found.
- Video (`@SFV`) and audio (`@SFA`) data chunks interleaved on the USM 3 kHz clock.
- Section-end chunks for the generated streams.

Video and audio packets are interleaved in timestamp order. When timestamps are equal, video is written before audio.

Media chunks are aligned to `0x20` bytes. Seek entries point to the byte offset of each MPEG-1 I-picture or H.264 IDR access unit in the final USM file. The seek metadata is sized before final offsets are known, then rebuilt with the calculated offsets; distinct placeholder values keep `ofs_byte` as a per-row `@UTF` field during the sizing pass.

The `@UTF` writer serializes per-row unique-column values in row-major order. Shared-column descriptors and values are serialized separately.

Current observed header values include:

- `fmtver = 0` in the CRID directory records.
- `mpeg_codec = 1` for MPEG-1 Video and `mpeg_codec = 5` for H.264.
- `mpeg_dcprec = 8` for MPEG-1 Video and `mpeg_dcprec = 11` for H.264. The H.264 value is an observed compatibility value, not a requirement of the H.264 codec.
- `num_channels` is stored as an 8-bit field in `AUDIO_HDRINFO`.

The CRID directory buffer and bitrate fields are estimates. The current directory metadata uses signed 32-bit size fields, so output is limited to less than 2 GiB.

### File and memory handling

The muxer uses a two-pass layout/write process. It first scans the elementary video stream and builds packet descriptors, parses ADX packet ranges, and calculates chunk sizes and seek offsets. It then writes the CRID header, stream headers, metadata, and interleaved media to a temporary output file.

Video is spooled to a temporary `.m1v` or `.264` file. ADX packet data is read directly from the original ADX file. The muxer does not retain complete compressed media tracks or construct every media chunk in memory; file-backed packet data is copied with bounded-size buffers.

The completed output is synced and closed before it is renamed into place. A failed mux therefore does not install a partially written destination file.

## Packet encryption and decryption

This project implements the CRI USM packet transform used by `usmbreak`. It is a format-compatibility mechanism, **not modern cryptography** and must not be relied on to protect confidential media.

A non-zero shared key derives separate 64-byte video and 32-byte audio keys. Only the lower 56 bits of the supplied key are used.

### Encryption when muxing

When encryption is enabled, the muxer applies the transform while writing eligible media chunks:

- `@SFV` video payloads shorter than `0x240` bytes are copied unchanged. For eligible packets, the first `0x40` payload bytes remain clear and the remainder uses the rolling XOR transform. The rolling state is reset from the derived video key for each packet.
- `@SFA` ADX stream-data payloads shorter than `0x141` bytes are copied unchanged. For eligible packets, the first `0x140` payload bytes remain clear and the rest is XORed with the repeating 32-byte audio key.
- `AUDIO_HDRINFO`, chunk headers, padding, metadata, CRID data, and section-end chunks are not encrypted.

Encryption does not change packet sizes or calculated seek offsets. The muxer currently emits ADX audio, not HCA audio.

### Decrypting an existing USM

The decryptor processes an existing USM chunk by chunk. It decrypts eligible `@SFV` and `@ALP` video payloads and ADX `@SFA` stream-data payloads. It preserves chunk headers, header extensions, padding, metadata, section markers, and other non-media chunks.

The decryptor inspects `AUDIO_HDRINFO` to identify HCA (`audio_codec = 4`). HCA audio payloads are copied unchanged because HCA uses a separate encryption scheme. The audio header itself is never transformed.

Video decryption processes the packet tail first to recover the rolling state and lookahead needed for the middle portion, then writes the plaintext in its original byte order. Audio decryption preserves its clear prefix and applies the repeating audio key to the remaining bytes. Both paths use bounded 64 KiB buffers rather than loading complete media packets into memory. The small `AUDIO_HDRINFO` table is read for HCA detection, with a 16 MiB size limit.

The decryptor validates chunk boundaries and rejects truncated or malformed chunk layouts. It writes to a temporary file in the destination directory, syncs and closes that file, then renames it into place only after the full input has been processed. A failed decryption does not replace an existing destination file with partial output.

The package API is:

```go
if err := usm.DecryptFile(inputPath, outputPath, key); err != nil {
    return err
}
```

## Go package API

The muxer is also exposed as a package function:

```go
stats, err := usm.MuxFiles(videoPath, audioPath, outputPath, usm.Config{
    FFmpeg:        "ffmpeg",
    FFprobe:       "ffprobe",
    EncryptionKey: 0x123456789ABCDEF0, // omit or use 0 for no encryption
})
if err != nil {
    return err
}
_ = stats
```

`MuxFiles` returns a `Stats` value containing the output size, video dimensions, frame rate, video frame count and byte count, and audio sample rate, channel count, sample count, and byte count.

## Limitations

- The muxer accepts one video stream and one ADX audio stream. It does not generate additional audio tracks, alpha streams, subtitles, or HCA audio.
- The first video stream must be MPEG-1 Video or H.264/AVC. MPEG-2, MPEG-4 Visual, VP9, HEVC, and other codecs are not accepted by the current input path.
- H.264 extraction requires FFmpeg's `h264_mp4toannexb` and `h264_metadata` bitstream filters. The scanner depends on the resulting AUD-delimited Annex B stream and does not parse H.264 slice headers.
- The muxer requires constant-frame-rate video. Its current average-versus-nominal frame-rate check may reject unusual streams or fail to characterize every valid timing pattern.
- Video timestamps are regenerated from frame/access-unit order and the probed frame rate. Original PTS/DTS values and decode-order timing are not preserved. MPEG-1 and H.264 streams with B-pictures or other reordering behavior require target-player testing.
- ADX must be standard, unencrypted version 3 with flags set to zero, 18-byte blocks, 4 bits/sample, and one or two channels. Encrypted ADX, alternate ADX versions, loop metadata, and other ADX layouts are not supported by the muxer.
- ADX trailing data must be absent or consist of the expected 18-byte EOF frame. Other trailing-data formats are rejected.
- HCA is not supported as muxer input. The decryptor only recognizes HCA audio and leaves its payload untouched; it does not implement HCA decryption.
- The decryptor supports the packet transform described above. It is not a general-purpose USM repair tool and does not decrypt other CRI encryption schemes.
- Directory buffer and bitrate metadata are estimates.
- Output is limited to less than 2 GiB by the current signed 32-bit CRID size fields.
- Memory use grows with the number of video pictures/access units, ADX packets, and metadata entries because their descriptors are retained. Compressed media payloads are file-backed instead of being held in memory. Video extraction also requires temporary disk space approximately equal to the extracted elementary stream, in addition to the final USM output.

## Validation

Run the Go tests and static checks:

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Run the synthetic integration test (requires FFmpeg with MPEG-1 and ADX encoders):

```sh
./scripts/integration-test.sh
```

The integration test exercises an MPEG-1-in-MP4 plus ADX muxing path and checks FFmpeg demuxer interoperability by comparing decoded video and audio output. It does not establish compatibility with every CRIWARE runtime or game, and it does not validate the H.264 path end to end.

The H.264 scanner has unit tests for AUD-based splitting, IDR detection, multiple slices in one access unit, and an AUD start code crossing the scanner's buffer boundary. H.264 end-to-end muxing and target-runtime playback should be validated separately.

A generated MPEG-1 USM has been confirmed to play video in one target game. This is an initial compatibility result for that MPEG-1 test case, not a guarantee for other games, metadata combinations, timestamps, or audio playback.

## References

- [FFmpeg USM demuxer](https://ffmpeg.org/doxygen/trunk/usmdec_8c_source.html)
- [WannaCRI](https://github.com/donmai-me/WannaCRI) — USM writer and CRI `@UTF` implementation
- [VGMstream CRI UTF parser](https://github.com/vgmstream/vgmstream/blob/master/src/util/cri_utf.c)
- [USM chunk and UTF reverse-engineering notes](https://manalogues.com/posts/2024/02/28)
