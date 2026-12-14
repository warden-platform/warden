//go:build !linux

package connector

import (
	"fmt"
	"net"
)

// peerCredential is unavailable off Linux. The privileged helper only ships for
// Linux, so any other build refuses to serve rather than silently skipping the
// caller identity check.
func peerCredential(net.Conn) (uint32, error) {
	return 0, fmt.Errorf("peer credential verification requires Linux")
}
