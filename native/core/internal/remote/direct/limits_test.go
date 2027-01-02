package direct

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

func TestHandshakesAreLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLimits()
		// begins is how many of these begin and are over at once.
		begins := func(address string, count int) (begun int) {
			for range count {
				if over, ok := l.admit(netip.MustParseAddr(address)); ok {
					over()
					over() // The second time does nothing.
					begun++
				}
			}
			return begun
		}
		if got := begins("192.0.2.1", 20); got != sourceBurst {
			t.Errorf("%d in a row", got)
		}
		if got := begins("::ffff:192.0.2.1", 1); got != 0 {
			t.Error("another way to write an address is another source")
		}
		time.Sleep(2 * sourceRefill)
		if got := begins("192.0.2.1", 5); got != 2 {
			t.Errorf("%d after a while", got)
		}
		// All of a network of IPv6 are one source.
		if got := begins("2001:db8::1", 6) + begins("2001:db8::ffff:2", 6); got != sourceBurst {
			t.Errorf("%d of one network", got)
		}
		time.Sleep(time.Hour)
		got := 0
		for _, address := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"} {
			got += begins(address, sourceBurst)
		}
		if got != totalBurst {
			t.Errorf("%d of all sources", got)
		}
		time.Sleep(time.Hour)
		begins("192.0.2.9", 1)
		if len(l.sources) != 1 {
			t.Errorf("knows %d sources", len(l.sources))
		}
		var overs []func()
		for _, address := range []string{"192.0.2.1", "192.0.2.1", "192.0.2.1", "192.0.2.1", "192.0.2.1", "192.0.2.2"} {
			if over, ok := l.admit(netip.MustParseAddr(address)); ok {
				overs = append(overs, over)
			}
		}
		if len(overs) != handshakesEach+1 {
			t.Errorf("%d at once", len(overs))
		}
		overs[0]()
		if begins("192.0.2.1", 1) != 1 {
			t.Error("none begins after one is over")
		}
	})
}
