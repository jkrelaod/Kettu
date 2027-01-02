package forward

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func TestReadsTheTableOfTheKernel(t *testing.T) {
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		t.Skip("the words of the table are of another order")
	}
	got := socketsIn(`  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 12345
   1: 00000000:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 12346
   2: 0100007F:0BB9 0100007F:C000 01 00000000:00000000 00:00000000 00000000  1000        0 12347
   3: 00000000000000000000000001000000:1435 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 22222
   4: 0000000000000000FFFF00000100007F:1F91 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 22223
   5: 0100007F:XY 0:0 0A 0 0 0 0 0 1
   6: 01:0BB8 0:0 0A 0 0 0 0 0 1
`)
	if want := "[{{127.0.0.1 3000 } 12345} {{::1 5173 } 22222} {{127.0.0.1 8081 } 22223}]"; fmt.Sprint(got) != want {
		t.Errorf("reads %v", got)
	}
}
