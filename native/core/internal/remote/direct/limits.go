// Package direct listens for devices that reach this computer without a relay, on the same network, over
// a VPN or through a port the owner forwards. Browsers come to the same port.
package direct

import (
	"maps"
	"net/netip"
	"sync"
	"time"
)

const (
	// One source may begin this many handshakes in a row and then one each refill, which leaves room for
	// a few devices that try again.
	sourceBurst  = 10
	sourceRefill = 6 * time.Second
	// The same of all sources, since those behind a port forwarder look like one. It bounds what a scan
	// costs.
	totalBurst  = 30
	totalRefill = 2 * time.Second

	// Handshakes that go on at once, in all and of one source.
	handshakes     = 16
	handshakesEach = 4
)

// sourceOf is what counts as one source: an IPv4 address, or the /64 of an IPv6 one, all of which one
// computer can have.
func sourceOf(address netip.Addr) netip.Prefix {
	address = address.Unmap().WithZone("")
	bits := address.BitLen()
	if address.Is6() {
		bits = 64
	}
	source, _ := address.Prefix(bits)
	return source
}

// slots are how many may be at something at once.
type slots struct {
	// most is that of all, and each that of one source.
	most, each int

	mu    sync.Mutex
	taken int
	by    map[netip.Prefix]int
}

func newSlots(most, each int) *slots {
	return &slots{most: most, each: each, by: map[netip.Prefix]int{}}
}

func (s *slots) take(source netip.Prefix) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taken >= s.most || s.by[source] >= s.each {
		return false
	}
	s.taken++
	s.by[source]++
	return true
}

func (s *slots) give(source netip.Prefix) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taken--
	if s.by[source]--; s.by[source] == 0 {
		delete(s.by, source)
	}
}

// bucket holds what is left to spend, as of a time.
type bucket struct {
	left float64
	at   time.Time
}

func (b bucket) now(most float64, refill time.Duration) bucket {
	now := time.Now()
	return bucket{min(most, b.left+float64(now.Sub(b.at))/float64(refill)), now}
}

// limits are how many handshakes may begin.
type limits struct {
	going *slots

	mu      sync.Mutex
	sources map[netip.Prefix]bucket
	total   bucket
}

func newLimits() *limits {
	return &limits{going: newSlots(handshakes, handshakesEach), sources: map[netip.Prefix]bucket{},
		total: bucket{totalBurst, time.Now()}}
}

// admit lets a handshake begin, and gives what is to be called once it is over, any number of times.
func (l *limits) admit(address netip.Addr) (over func(), ok bool) {
	source := sourceOf(address)
	if !l.going.take(source) {
		return nil, false
	}
	if !l.spend(source) {
		l.going.give(source)
		return nil, false
	}
	return sync.OnceFunc(func() { l.going.give(source) }), true
}

func (l *limits) spend(source netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	own, known := l.sources[source]
	if own = own.now(sourceBurst, sourceRefill); !known {
		own.left = sourceBurst
	}
	total := l.total.now(totalBurst, totalRefill)
	if own.left < 1 || total.left < 1 {
		return false
	}
	own.left--
	total.left--
	l.total = total
	l.sources[source] = own
	// Those that have all of it again are as good as new.
	maps.DeleteFunc(l.sources, func(_ netip.Prefix, b bucket) bool { return b.now(sourceBurst, sourceRefill).left >= sourceBurst })
	return true
}
