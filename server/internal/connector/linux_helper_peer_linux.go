//go:build linux

package connector

import (
	"fmt"
	"net"
	"syscall"
)

// peerCredential returns the effective UID of the process on the other end of
// a Unix domain socket connection. The kernel reports it via SO_PEERCRED, so
// it cannot be forged by the caller.
func peerCredential(connection net.Conn) (uint32, error) {
	unixConnection, ok := connection.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("connection is not a unix socket")
	}
	raw, err := unixConnection.SyscallConn()
	if err != nil {
		return 0, err
	}
	var credential *syscall.Ucred
	var credentialErr error
	if err := raw.Control(func(fd uintptr) {
		credential, credentialErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credentialErr != nil {
		return 0, credentialErr
	}
	if credential == nil {
		return 0, fmt.Errorf("peer credential unavailable")
	}
	return credential.Uid, nil
}
