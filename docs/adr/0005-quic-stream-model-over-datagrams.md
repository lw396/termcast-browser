# Reliable Control Stream and Cancelable Video Unidirectional Streams Over QUIC Datagrams

Over `quic-go` UDP in Phase 2, we carry all `ControlMessage` traffic on one persistent bidirectional QUIC stream and send compressed video frames over independent unidirectional QUIC streams (per frame or keyframe GOP) that call `CancelWrite` to drop stale queued frames when newer frames arrive, paired with a `request_keyframe` (PLI) control message for fast recovery. This eliminates TCP head-of-line blocking between frames without reimplementing MTU fragmentation and reassembly.

## Considered Options

- **RFC 9221 QUIC Datagrams**: Avoids stream state overhead, but typical H.264/VP8 frames (10–80 KB) far exceed the ~1200-byte UDP datagram MTU; custom fragmentation/reassembly makes losing a single fragment corrupt an entire frame and increases visual artifacts under inter-frame compression.
- **Single multiplexed QUIC stream for both control and video**: Simpler, but reintroduces head-of-line blocking between consecutive video frames and control input, defeating the primary reason for adding QUIC over SSH.

## Consequences

- Input, navigation, clipboard, and `WorkspaceState` messages are strictly ordered and reliable on the control stream.
- Stale video frames are canceled in flight rather than delaying newer frames, and decode/drop gaps recover quickly via `request_keyframe` PLI.
- Both SSH (`StreamSession`) and QUIC (`QUICSession`) continue to implement the same `transport.Session` interface, allowing atomic hot-upgrade within a single `Viewing Session` without disrupting the `Personal Browser`.
