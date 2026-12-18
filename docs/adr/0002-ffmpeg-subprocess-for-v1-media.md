# External ffmpeg Subprocess Behind Media Interfaces for v1

For v1 video encoding and decoding (H.264 / VP8), `internal/media` drives an external `ffmpeg` subprocess over pipes instead of linking CGO codec libraries (`openh264`, `libvpx`, `libavcodec`). This keeps the binary `CGO_ENABLED=0` for effortless Linux/macOS cross-compilation and fast end-to-end validation while isolating the codec backend behind `media.Encoder` and `media.Decoder`.

## Considered Options

- **Static CGO codec libraries**: Zero external runtime dependency and avoids pipe copies, but adds C toolchain/static-library build complexity and slows cross-platform iteration before latency and UX are validated.

## Consequences

- Both local and remote environments require `ffmpeg` on `PATH` (or reusing Playwright's bundled `ffmpeg`) in v1.
- Swapping to an embedded CGO codec later is localized to `internal/media` without changing capture, transport, or terminal rendering.
