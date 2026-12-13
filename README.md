# usm-muxer

An experimental Go USM muxer and packet decryptor for **MPEG-1 Video or H.264 + CRI ADX** files.

It accepts:

- An MP4 whose first video stream is MPEG-1 Video (`mpeg1video`) or H.264/AVC (`h264`).
- A standard, unencrypted ADX type-3 audio file (18-byte blocks, 4 bits/sample, mono or stereo).

It does not decode or re-encode either media stream. FFmpeg/FFprobe are used to inspect the MP4 and stream-copy its video into a temporary elementary-stream file. For H.264, FFmpeg bitstream filters convert MP4's length-prefixed AVC samples to Annex B and insert access-unit delimiters (AUDs); this changes the bitstream representation but does not re-encode the video. ADX parsing, CRI `@UTF` serialization, USM chunk creation, metadata, seek records, and interleaving are implemented in Go using the standard library.

## Build

```sh
go build -o usmmux ./cmd/usmmux
go build -o usmdec ./cmd/usmdec
```

Requirements: Go 1.22+ and `ffmpeg`/`ffprobe` available in `PATH`. H.264 input additionally requires FFmpeg builds that include the `h264_mp4toannexb` and `h264_metadata` bitstream filters.

## Usage

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm
```

Enable USM packet encryption by supplying a shared key. The key accepts decimal or `0x`-prefixed hexadecimal notation:

```sh
./usmmux -video input.mp4 -audio input.adx -o output.usm -key 0x123456789ABCDEF0
```

Omit `-key`, or pass `-key 0`, to write an unencrypted USM. Only the lower 56 bits participate in key derivation; the CLI warns when higher bits are set. Override executable paths with `-ffmpeg` and `-ffprobe`.

Decrypt an encrypted USM with the same shared key:

```sh
./usmdec -i encrypted.usm -o decrypted.usm -key 0x123456789ABCDEF0
```

The decryptor is a separate command and does not invoke FFmpeg. It preserves chunk layout and writes to a temporary file before installing the completed output.

## Current implementation

- One video stream (`@SFV`), either MPEG-1 Video or H.264, and one ADX audio stream (`@SFA`).
- CRID directory with global, video, and audio `CRIUSF_DIR_STREAM` records.
- `VIDEO_HDRINFO` and `AUDIO_HDRINFO` stream-header tables.
- MPEG-1 picture splitting with sequence, GOP, extension, and user-data prefix handling.
- H.264 access-unit splitting using AUD NAL units inserted by FFmpeg; IDR NAL units are marked as random-access points.
- A `VIDEO_SEEKINFO` index containing entries for MPEG-1 I-pictures or H.264 IDR access units.
- A minimal Sofdec `TMPGEXS`/`IDCPREC` MPEG user-data compatibility record for MPEG-1 video.
- ADX header carried as the first audio data packet, followed by untouched compressed ADX blocks.
- ADX EOF termination: existing 18-byte EOF frames are preserved; inputs without one receive a generated terminator.
- Audio/video chunks interleaved on a 3 kHz clock.
- `0x800`-byte CRID header sector and `0x20`-byte media-chunk alignment.
- Optional CRI-compatible packet encryption using a shared 64-bit key (the lower 56 bits are effective).
- A standalone USM decryptor (`cmd/usmdec`) for the packet encryption scheme implemented by `usmbreak`.
- Temporary-file output followed by rename, so a failed mux does not leave a partially written destination.
- File-backed media handling: video is spooled to a temporary `.m1v` or `.264` file, ADX frames are read from the original `.adx`, and media chunks are copied to the output with bounded-size buffers.
- Two-pass layout: the first pass scans picture/access-unit boundaries and calculates packet sizes/seek offsets; the second pass writes chunks directly to the output file.

## Implementation details and compatibility findings

### MPEG-1 video

The MPEG-1 scanner recognizes picture start codes and tracks relevant prefixes:

- `0xB2`: user data
- `0xB3`: sequence header
- `0xB5`: extension
- `0xB8`: GOP header

When a prefix occurs between pictures, it is associated with the next picture packet rather than being detached from the following picture. This preserves the ordering and association of MPEG headers and metadata when splitting the elementary stream into USM video chunks.

The muxer also emits a compact Sofdec `TMPGEXS`/`IDCPREC` user-data record. This is a targeted compatibility measure, not a general MPEG bitstream patcher or codec conversion.

### H.264 video

The H.264 path accepts an H.264 video stream in the input MP4 and asks FFmpeg to stream-copy it through these bitstream filters:

```text
h264_mp4toannexb,h264_metadata=aud=insert
```

`h264_mp4toannexb` converts MP4's length-prefixed AVC NAL units to Annex B start-code framing. `h264_metadata=aud=insert` inserts an Access Unit Delimiter (AUD) NAL for each access unit. The Go scanner uses those delimiters to identify the byte range for each `@SFV` data packet; it does not parse H.264 slice headers or decode pictures.

An access unit is marked as a keyframe when it contains an IDR NAL unit (NAL unit type 5). Those access units are included in `VIDEO_SEEKINFO`.

The H.264 `VIDEO_HDRINFO` uses `mpeg_codec = 5`. Its `framerate_n` and `framerate_d` retain the probed source rational (for example, `30000/1001`) rather than normalizing it to a denominator of 1000. The current compatibility value for `mpeg_dcprec` is 11, based on observed CRI-generated H.264 USMs; this field is not part of H.264 decoding itself and should be checked against additional target files/runtimes.

The scanner expects the AUDs inserted by FFmpeg. It retains leading parameter sets and other bytes with the first access unit, and stores only packet offsets, sizes, and IDR flags in memory.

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
- `mpeg_codec = 1` for MPEG-1 and `mpeg_codec = 5` for H.264 in `VIDEO_HDRINFO`.
- `mpeg_dcprec = 8` for MPEG-1 and `mpeg_dcprec = 11` for H.264 in `VIDEO_HDRINFO`.
- MPEG-1 frame rate is represented with a denominator of 1000; H.264 retains the probed rational numerator and denominator.
- `num_channels` is encoded as an 8-bit field in `AUDIO_HDRINFO`.

These layouts are based on observations from existing USM files and interoperability testing. In particular, the H.264 `mpeg_dcprec` value should be treated as an observed compatibility value, not a general codec requirement.

### USM packet encryption

The muxer can optionally encrypt media payloads using the packet transform implemented by `usmbreak`. Encryption is enabled by setting a non-zero `Config.EncryptionKey`; zero leaves the output unencrypted:

```go
cfg := usm.Config{
    EncryptionKey: 0x123456789ABCDEF0,
}
```

Only the lower 56 bits of the supplied `uint64` participate in key derivation. Separate 64-byte video and 32-byte audio keys are derived from that shared key.

The implementation follows the observed packet rules:

- `@SFV` video payloads shorter than `0x240` bytes are left unchanged. Eligible packets retain their first `0x40` payload bytes, and the remaining bytes use the rolling XOR transform. The rolling state is reset from the derived video key for each packet.
- `@SFA` audio stream-data payloads shorter than `0x141` bytes are left unchanged. Eligible packets retain their first `0x140` payload bytes; the remainder is XORed against the repeating 32-byte audio key.
- `@SFA` `AUDIO_HDRINFO` header chunks are left unchanged, matching `usmbreak`. CRID, metadata, chunk headers, padding, and section-end chunks are also left unchanged.

Encryption is performed while writing file-backed media, using bounded buffers rather than loading a complete video frame or audio packet into memory. The transform does not change packet sizes or offsets. This is the CRI USM compatibility transform, not modern cryptographic protection; it should not be treated as a secure way to protect confidential media.

The CLI exposes the same setting through `-key`. It accepts decimal or `0x`-prefixed hexadecimal input; zero disables encryption. The CLI warns if bits above the effective lower 56 are set.

### USM packet decryption

The standalone `usmdec` command decrypts existing USM files without demuxing or decoding their media:

```sh
./usmdec -i encrypted.usm -o decrypted.usm -key 0x123456789ABCDEF0
```

The package API is:

```go
if err := usm.DecryptFile(inputPath, outputPath, key); err != nil {
    return err
}
```

The decryptor ports the packet transforms from `usmbreak`:

- The shared key is reduced to its effective lower 56 bits and used to derive separate 64-byte video and 32-byte audio keys.
- `@SFV` and `@ALP` stream/header payloads shorter than `0x240` bytes are copied unchanged. For eligible packets, the first `0x40` bytes are clear. Decryption processes the tail beginning at payload offset `0x140` first, then uses its first `0x100` decrypted bytes to recover the middle block at `0x40..0x13f`. The rolling state is reset for each packet.
- `@SFA` audio stream payloads shorter than `0x141` bytes are copied unchanged. Eligible ADX packets retain their first `0x140` bytes; the remainder is XORed with the repeating 32-byte audio key.
- `AUDIO_HDRINFO` is inspected for `audio_codec = 4`. HCA audio payloads are left untouched because HCA uses a separate encryption scheme. The audio header itself is never modified.
- CRID, other metadata, section-end chunks, chunk headers, header extensions, and padding are copied unchanged.

Media payloads are processed with bounded 64 KiB buffers. Video decryption makes an initial pass over each packet's tail to recover the rolling state and required lookahead, then writes the decrypted packet in original byte order. The decryptor does not load complete video packets or audio packets into memory; only the small `AUDIO_HDRINFO` table is read for HCA detection (with a 16 MiB safety limit).

The output is written to a temporary file in the destination directory, synced, and renamed into place only after every chunk has been validated and processed. A malformed or truncated chunk therefore does not leave a partial destination file. The transform is a CRI compatibility mechanism, not modern cryptographic protection.

## Limitations

- Video input must be an MP4 whose first video stream probes as `mpeg1video` or `h264`; MPEG-2, MPEG-4 Visual, VP9, and other codecs are rejected.
- H.264 extraction requires FFmpeg's `h264_mp4toannexb` and `h264_metadata` bitstream filters. The access-unit scanner relies on AUD NAL units inserted during extraction.
- ADX input must be ordinary, unencrypted type 3 with 18-byte blocks and 4 bits/sample. Only mono and stereo are supported.
- The muxer does not generate alpha streams, subtitles, HCA audio, additional audio tracks, or alternate codec layouts. Its encryption path covers the supported MPEG-1/H.264 video and ADX audio streams. The decryptor recognizes HCA audio and leaves it untouched, matching `usmbreak`; it does not decrypt HCA's separate encryption scheme.
- Video is treated as constant-frame-rate. The current VFR check compares FFprobe's average and nominal frame rates; unusual but valid stream time bases may need special handling.
- Video packet timestamps are generated from access-unit/picture order and the probed frame rate; source packet PTS/DTS values are not preserved. MPEG-1 streams with complex B-picture/reordering behavior and H.264 streams with B-pictures/reordering need validation against target playback software.
- H.264 access-unit boundaries are identified through AUD NAL units rather than parsing slice headers. Streams or FFmpeg builds that do not produce the expected AUD-delimited Annex B output are unsupported by this scanner.
- Directory buffer and bitrate values are estimates.
- The current CRID metadata uses signed 32-bit size fields, so output is limited to less than 2 GiB.
- ADX EOF handling currently recognizes the expected 18-byte terminator using its four-byte marker. Other trailing-data layouts are unsupported.
- The muxer retains packet descriptors (picture/access-unit offsets, sizes, keyframe flags, and ADX packet ranges) plus small metadata tables in memory. It does **not** retain the compressed video/audio payloads or complete generated media chunks. Memory therefore scales with packet count and metadata, not total media byte size; the video spool and final USM consume disk space instead.
- Video extraction currently requires temporary disk space approximately equal to the extracted video elementary stream, in addition to the final USM output.

## Validation

Run the Go unit tests and static checks:

```sh
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Run the synthetic end-to-end test (requires FFmpeg with MPEG-1 and ADX encoders):

```sh
./scripts/integration-test.sh
```

The current integration test creates an MPEG-1-in-MP4 input and an ADX input, muxes them, checks that FFprobe recognizes both tracks, then compares decoded video pixels and audio PCM from the original inputs and resulting USM. It validates FFmpeg-demuxer interoperability for that test case; it does **not** establish compatibility with every CRIWARE runtime or game, and it does not by itself validate the H.264 path.

The H.264 access-unit scanner has synthetic unit tests for AUD-based splitting, IDR detection, multiple slices within an access unit, and an AUD start code crossing the scanner buffer boundary. An H.264 end-to-end test and target-runtime playback test should be added before treating H.264 interoperability as established.

A generated MPEG-1 USM has also been confirmed to play its video in a target game. This is an initial real-runtime compatibility result for the MPEG-1 path, not a guarantee that every game will accept the same metadata, timestamps, or codec layout. H.264 playback and audio playback should be validated separately.

## Format references

- [FFmpeg USM demuxer](https://ffmpeg.org/doxygen/trunk/usmdec_8c_source.html)
- [WannaCRI](https://github.com/donmai-me/WannaCRI) (USM writer and CRI `@UTF` implementation)
- [VGMstream CRI UTF parser](https://github.com/vgmstream/vgmstream/blob/master/src/util/cri_utf.c)
- [USM chunk/UTF reverse-engineering notes](https://manalogues.com/posts/2024/02/28)
