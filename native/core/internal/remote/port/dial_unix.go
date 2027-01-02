//go:build !windows

package port

import (
	"context"
	"io"
	"net"
)

func dial(ctx context.Context, address string) (io.ReadWriteCloser, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", address)
}
