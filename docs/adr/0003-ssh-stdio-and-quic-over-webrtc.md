# SSH Stdio Stream and Optional QUIC Instead of WebRTC

We dropped WebRTC (`pion/webrtc`, SDP, ICE, RTP, SCTP) in favor of a transport-agnostic framing layer (`internal/transport`) with an automatic SSH `stdin`/`stdout` binary stream in Phase 1 (`ssh <host> termcast-browser connect`) and an optional `quic-go` UDP fast-path in Phase 2. Because both ends are our own Go binary rather than a web browser, WebRTC's browser-oriented signaling and media stack adds heavy accidental complexity without helping zero-port SSH environments.

## Considered Options

- **WebRTC UDP (`pion/webrtc` + `ICEUDPMux`)**: Good packet-loss resilience, but requires either an open server UDP port or Tailscale/WireGuard, cannot run over OpenSSH/Rex/Herdr port forwarding, and requires SDP/ICE/RTP H.264 packetization plumbing.
- **UDP-over-TCP inside SSH (`socat` / tun)**: Still suffers full TCP head-of-line blocking while adding double encryption and dual congestion-control meltdown.

## Consequences

- Phase 1 works anywhere SSH works with zero open firewall ports, zero manual port forwarding, and zero Tailscale/VPN setup.
- Phase 2 can add `quic-go` UDP using the exact same video/control frame payloads: SSH bootstrap returns QUIC candidate addresses, cert fingerprint, and a one-time token; if UDP connects within ~300ms it upgrades seamlessly, otherwise it stays on the already-open SSH stream.
