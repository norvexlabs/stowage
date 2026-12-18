//go:build !linux

package install

import (
	"errors"
	"syscall"
)

// bindToDevice is Linux's: the host daemon runs nowhere else.
func bindToDevice(string) func(network, addr string, c syscall.RawConn) error {
	return func(string, string, syscall.RawConn) error {
		return errors.New("a connection is held to a link on Linux alone")
	}
}
