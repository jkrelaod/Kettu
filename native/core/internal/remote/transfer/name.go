package transfer

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kettuai/kettu/native/core/internal/js"
)

const (
	// longestName is how many bytes the disks of every system take.
	longestName = 255
	// unfinished is what the names of the inbox's files begin with before they are whole.
	unfinished = ".kettu-drop-"
)

// reserved are the names of devices on Windows, whatever follows their first dot.
var reserved = regexp.MustCompile(`(?i)^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\..*)?$`)

// isName tells whether a file may be saved under a name that came from a device: one that leads to no
// other folder, looks like what it is, and works on every system.
func isName(name string) bool {
	return name != "" && len(name) <= longestName && name == js.Trim(name) &&
		!strings.ContainsFunc(name, isHidden) && !strings.ContainsAny(name, `/\<>:"|?*`) &&
		!strings.HasSuffix(name, ".") && !reserved.MatchString(name) && !strings.HasPrefix(name, unfinished)
}

// isHidden tells the characters that cannot be seen or that turn the text around them.
func isHidden(r rune) bool {
	return r < 0x20 || r == 0x7f || r == '\u200e' || r == '\u200f' || '\u202a' <= r && r <= '\u202e' ||
		'\u2066' <= r && r <= '\u2069'
}

// numbered is the n-th name to try for a file, such as "a (1).txt". Its ending stays when it gets too long.
func numbered(name string, n int) string {
	if n == 0 {
		return name
	}
	stem, ending := name, ""
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && dot < len(name)-1 {
		stem, ending = name[:dot], name[dot:]
	}
	ending = " (" + strconv.Itoa(n) + ")" + ending
	room := max(1, longestName-len(ending))
	for len(stem) > room {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	if stem == "" {
		stem = "file"
	}
	return stem + ending
}
