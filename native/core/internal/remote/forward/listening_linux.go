package forward

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// listening reads the kernel's table of connections.
func listening(context.Context) ([]Port, error) {
	var ports []Port
	sockets := map[string][]int{} // The ports of each socket.
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		text, _ := os.ReadFile(name)
		for _, found := range socketsIn(string(text)) {
			sockets[found.socket] = append(sockets[found.socket], len(ports))
			ports = append(ports, found.Port)
		}
	}
	for socket, name := range programs(sockets) {
		for _, i := range sockets[socket] {
			ports[i].Process = name
		}
	}
	return ports, nil
}

type listener struct {
	Port
	socket string
}

// socketsIn reads a table such as /proc/net/tcp. Its addresses are words in the order of this computer.
func socketsIn(table string) (found []listener) {
	for line := range strings.Lines(table) {
		// sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" { // That is TCP_LISTEN.
			continue
		}
		address, port, _ := strings.Cut(fields[1], ":")
		bytes, err := hex.DecodeString(address)
		n, bad := strconv.ParseUint(port, 16, 16)
		if err != nil || bad != nil {
			continue
		}
		for word := range slices.Chunk(bytes, 4) {
			if len(word) == 4 {
				binary.BigEndian.PutUint32(word, binary.NativeEndian.Uint32(word))
			}
		}
		if at, ok := netip.AddrFromSlice(bytes); ok {
			if port, ok := loopbackAt(at, int(n)); ok {
				found = append(found, listener{port, fields[9]})
			}
		}
	}
	return found
}

// programs finds whose sockets these are, as far as this user may see that.
func programs(sockets map[string][]int) map[string]string {
	names := map[string]string{}
	processes, _ := filepath.Glob("/proc/[0-9]*")
	for _, process := range processes {
		if len(names) == len(sockets) {
			break
		}
		files, _ := os.ReadDir(process + "/fd")
		for _, file := range files {
			to, _ := os.Readlink(process + "/fd/" + file.Name())
			socket, ok := strings.CutPrefix(to, "socket:[")
			if socket = strings.TrimSuffix(socket, "]"); !ok || sockets[socket] == nil || names[socket] != "" {
				continue
			}
			name, _ := os.ReadFile(process + "/comm")
			names[socket] = string(name)
		}
	}
	return names
}
