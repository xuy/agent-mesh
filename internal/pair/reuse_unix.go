//go:build !windows

package pair

import (
	"context"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenReuseUDP binds a UDP socket with SO_REUSEADDR and SO_REUSEPORT so the
// coordinator's passive KnockListener and `mesh invite --lan` can share the
// multicast discovery port on the same machine.
func listenReuseUDP(addr string) (net.PacketConn, error) {
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
				if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1); err != nil {
					serr = err
				}
			}); err != nil {
				return err
			}
			return serr
		},
	}
	return lc.ListenPacket(context.Background(), "udp4", addr)
}
