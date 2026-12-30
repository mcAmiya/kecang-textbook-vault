//go:build windows

package main

import (
	"errors"
	"syscall"
)

// WSAEADDRINUSE is Winsock error 10048. The syscall package on Windows does
// not export a named constant for it in every supported Go release.
const wsaAddrInUse syscall.Errno = 10048

func isAddressInUse(err error) bool {
	return errors.Is(err, wsaAddrInUse)
}
