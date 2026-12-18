package install

import (
	"errors"
	"syscall"
)

// bindToDevice is a dialer's Control that holds its connection to the link iface: the kernel then
// takes that link's routes alone, whatever their metric.
func bindToDevice(iface string) func(network, addr string, c syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
		})
		return errors.Join(err, serr)
	}
}
