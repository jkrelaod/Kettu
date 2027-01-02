package forward

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestReadsNoMoreThanATableHas(t *testing.T) {
	table := make([]byte, 4+24)
	copy(table, []byte{9, 0, 0, 0, 2, 0, 0, 0, 127, 0, 0, 1, 0x0B, 0xB8})
	table[4+20] = 7
	if got := rowsIn(table, windows.AF_INET); len(got) != 1 || got[0].Port != (Port{Host: "127.0.0.1", Port: 3000}) || got[0].process != 7 {
		t.Errorf("reads %v", got)
	}
}
