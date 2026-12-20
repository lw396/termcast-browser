# Local Raw Passthrough and Hardware-Accelerated ffmpeg Over CGO Codecs

We continue to keep `termcast-browser` a `CGO_ENABLED=0` pure-Go single binary for Phase 2: local mode bypasses video compression completely with raw RGBA frame passthrough over the local Unix Socket (requiring no `ffmpeg`), while remote mode keeps external `ffmpeg` subprocesses behind `internal/media` interfaces—adding runtime hardware-encoder probing (`h264_videotoolbox`, `h264_nvenc`, `h264_vaapi` with single-frame verification and automatic software fallback), dynamic bitrate/keyframe control, and on-demand verified static `ffmpeg` download into user space when missing.

## Considered Options

- **Static CGO codec libraries (`openh264`, `libvpx`, `libavcodec`)**: Eliminates external `ffmpeg` processes and pipe copies, but breaks `CGO_ENABLED=0` cross-compilation and complicates four-platform release builds (`linux`/`darwin` × `amd64`/`arm64`) and remote binary sync.
- **v1 approach (require pre-installed `ffmpeg` on both ends, software encoding only)**: We did this in Phase 1 and moved on because local usage does not need lossy encoding at all, software-only encoding wastes CPU when hardware encoders exist, and requiring users to pre-install `ffmpeg` adds onboarding friction.

## Consequences

- Pure local usage (`termcast-browser` / `termcast-browser attach` with no host) has zero compression artifacts and zero `ffmpeg` dependency.
- Remote sessions remain `CGO_ENABLED=0` single-binary deployments while automatically using verified hardware acceleration when available and downloading a checksum-verified static `ffmpeg` into `$XDG_DATA_HOME/termcast-browser/ffmpeg/` when absent.
- Swapping to embedded codecs later remains isolated behind `media.Encoder` and `media.Decoder`.
