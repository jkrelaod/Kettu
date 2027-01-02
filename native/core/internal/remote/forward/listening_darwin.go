package forward

import (
	"context"
	"net/netip"
	"os/exec"
	"strings"
	"time"
)

// listening asks lsof, since only it may see the sockets of others. Without it nothing is found.
func listening(ctx context.Context) ([]Port, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "cn").Output()
	if err != nil {
		return nil, nil
	}
	return portsIn(string(out)), nil
}

// portsIn reads lines that say with their first letter what they hold: a process, its name, an address.
func portsIn(output string) (ports []Port) {
	program := ""
	for line := range strings.Lines(output) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		switch value := line[1:]; line[0] {
		case 'p':
			program = ""
		case 'c':
			program = value
		case 'n':
			at, err := netip.ParseAddrPort(strings.TrimSpace(strings.TrimSuffix(value, "(LISTEN)")))
			if err != nil {
				continue // Such as *:80, which is no server of this computer alone.
			}
			if port, ok := loopbackAt(at.Addr(), int(at.Port())); ok {
				port.Process = program
				ports = append(ports, port)
			}
		}
	}
	return ports
}
