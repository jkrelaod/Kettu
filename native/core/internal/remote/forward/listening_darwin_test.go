package forward

import (
	"fmt"
	"testing"
)

func TestReadsTheLinesOfLsof(t *testing.T) {
	got := portsIn(`p1001
cnode\x20--secret=leak
f12
n127.0.0.1:5173
n*:8080
p1002
n[::1]:4000
cpython3
n[::1]:8000
n192.168.1.9:9000
n
`)
	if want := `[{127.0.0.1 5173 node\x20--secret=leak} {::1 4000 } {::1 8000 python3}]`; fmt.Sprint(got) != want {
		t.Errorf("reads %v", got)
	}
}
