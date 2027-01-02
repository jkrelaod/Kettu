package forward

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// escaped is a character as some tools write it.
var escaped = regexp.MustCompile(`\\x[0-9a-fA-F]{2}`)

// longestProgram is how much of a program's name is told.
const longestProgram = 64

// programOf is the name of a program without its folder and without anything it was started with, which
// can hold a secret.
func programOf(text string) string {
	text = escaped.ReplaceAllStringFunc(text, func(code string) string {
		n, _ := strconv.ParseUint(code[2:], 16, 8)
		return string(rune(n))
	})
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	name := fields[0][strings.LastIndexAny(fields[0], `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	letters := []rune(name)
	return string(letters[:min(len(letters), longestProgram)])
}

// loopbackAt is a server at an address, unless others than this computer reach it there.
func loopbackAt(address netip.Addr, port int) (Port, bool) {
	address = address.Unmap()
	host := address.String()
	return Port{Host: host, Port: port}, (host == "127.0.0.1" || host == "::1") && port > 0
}
