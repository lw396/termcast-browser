//go:build !linux

package serve

import "net"

func killDaemonAtSocket(_ string) {}

func peerPID(_ net.Conn) int { return 0 }
