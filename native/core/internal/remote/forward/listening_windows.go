package forward

import (
	"context"
	"encoding/binary"
	"net/netip"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var tcpTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// listening reads the system's tables of connections.
func listening(context.Context) ([]Port, error) {
	var ports []Port
	names := map[uint32]string{}
	for _, family := range []uint32{windows.AF_INET, windows.AF_INET6} {
		table, err := tableOf(family)
		if err != nil {
			return nil, err
		}
		for _, row := range rowsIn(table, family) {
			if _, known := names[row.process]; !known {
				names[row.process] = programAt(row.process)
			}
			row.Process = names[row.process]
			ports = append(ports, row.Port)
		}
	}
	return ports, nil
}

// tableOf is the table of the servers of one family, with their processes.
func tableOf(family uint32) ([]byte, error) {
	const listeners = 3 // TCP_TABLE_OWNER_PID_LISTENER
	table := make([]byte, 16<<10)
	for {
		size := uint32(len(table))
		code, _, _ := tcpTable.Call(uintptr(unsafe.Pointer(&table[0])), uintptr(unsafe.Pointer(&size)), 0,
			uintptr(family), listeners, 0)
		switch err := windows.Errno(code); err {
		case windows.ERROR_SUCCESS:
			return table, nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			table = make([]byte, size+1<<10) // More may come meanwhile.
		default:
			return nil, err
		}
	}
}

type listener struct {
	Port
	process uint32
}

// rowsIn reads a table: the count of its rows, and those. The port has the order of the network.
func rowsIn(table []byte, family uint32) (found []listener) {
	// MIB_TCPROW_OWNER_PID is state, address, port, remote address and port, process, and
	// MIB_TCP6ROW_OWNER_PID is address, scope, port, remote address, scope and port, state, process.
	length, address, port, process := 24, 4, 8, 20
	width := 4
	if family == windows.AF_INET6 {
		length, address, port, process, width = 56, 0, 20, 52, 16
	}
	rows := table[4:]
	for range binary.LittleEndian.Uint32(table) {
		if len(rows) < length {
			break
		}
		at, _ := netip.AddrFromSlice(rows[address : address+width])
		if server, ok := loopbackAt(at, int(binary.BigEndian.Uint16(rows[port:]))); ok {
			found = append(found, listener{server, binary.LittleEndian.Uint32(rows[process:])})
		}
		rows = rows[length:]
	}
	return found
}

// programAt is the name of a process without its ending, or nothing when this user may not know it.
func programAt(process uint32) string {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, process)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(handle)
	path := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(path))
	if windows.QueryFullProcessImageName(handle, 0, &path[0], &size) != nil {
		return ""
	}
	name := filepath.Base(windows.UTF16ToString(path[:size]))
	if ending := filepath.Ext(name); strings.EqualFold(ending, ".exe") {
		name = name[:len(name)-len(ending)]
	}
	return name
}
