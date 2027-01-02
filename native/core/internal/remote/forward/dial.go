package forward

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/disk"
)

// fair is the least time each address of a host gets, also when it has many.
const fair = 2 * time.Second

// dial connects with the first of some addresses that answers. What is refused tells more than what is
// not there, so that is the error when both happen.
func dial(ctx context.Context, addresses []netip.Addr, port int) (*net.TCPConn, error) {
	var failed error
	for i, address := range addresses {
		turn, done := ctx, context.CancelFunc(func() {})
		if end, ok := ctx.Deadline(); ok && i < len(addresses)-1 {
			turn, done = context.WithTimeout(ctx, max(fair, time.Until(end)/time.Duration(len(addresses)-i)))
		}
		d := net.Dialer{KeepAlive: -1}
		conn, err := d.DialContext(turn, "tcp", netip.AddrPortFrom(address, uint16(port)).String())
		done()
		if err == nil {
			return conn.(*net.TCPConn), nil
		}
		if failed == nil || isRefused(err) {
			failed = err
		}
	}
	return nil, failed
}

func isRefused(err error) bool { return disk.Code(err) == "ECONNREFUSED" }

func isLate(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || disk.Code(err) == "ETIMEDOUT"
}

// codeOf is the system's name of an error, whose text would tell addresses of this computer.
func codeOf(err error) string { return cmp.Or(disk.Code(err), "EIO") }

// lookUp gives the addresses of a name as this computer knows them.
func lookUp(ctx context.Context, name string) ([]netip.Addr, error) {
	found, err := net.DefaultResolver.LookupNetIP(ctx, "ip", name)
	if len(found) > 0 || runtime.GOOS != "linux" {
		return found, err
	}
	// The names of a home network are known to parts of the system that only its own programs ask.
	out, other := exec.CommandContext(ctx, "getent", "ahosts", "--", name).Output()
	for line := range bytes.Lines(out) {
		if fields := strings.Fields(string(line)); len(fields) > 1 && fields[1] == "STREAM" {
			if address, err := netip.ParseAddr(fields[0]); err == nil {
				found = append(found, address)
			}
		}
	}
	if len(found) > 0 {
		return found, nil
	}
	return nil, cmp.Or(err, other)
}
