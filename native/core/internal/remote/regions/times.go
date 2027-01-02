package regions

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// timeEvery is how long a round trip counts as known.
	timeEvery = 4 * time.Hour
	pingFor   = 5 * time.Second
	// atOnce is how many regions are timed at the same time.
	atOnce = 4
)

// times are the round trips to regions, by origin.
type times struct {
	net *reach.Net

	mu    sync.Mutex
	known map[string]timed
	// busy are those being timed, whose channel is closed after that.
	busy map[string]chan struct{}
}

type timed struct {
	// rtt is in milliseconds, nil when the region did not answer.
	rtt *int64
	at  time.Time
}

// now is the time as the clock on the wall has it, which goes on while the computer sleeps.
func now() time.Time { return time.Now().Round(0) }

func newTimes(net *reach.Net) times {
	return times{net: net, known: map[string]timed{}, busy: map[string]chan struct{}{}}
}

func (t *times) of(origin string) *int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.known[origin].rtt
}

// measure times the regions whose round trip is not known, or with `all` every one of them, and returns
// once that is done. It tells whether anything changed.
func (t *times) measure(ctx context.Context, regions []relay.Region, all bool) (changed bool) {
	var left sync.WaitGroup
	free := make(chan struct{}, atOnce)
	var result sync.Mutex
	for _, region := range regions {
		t.mu.Lock()
		others := t.busy[region.URL]
		last, known := t.known[region.URL]
		if others == nil && (all || !known || time.Since(last.at) >= timeEvery) {
			done := make(chan struct{})
			t.busy[region.URL] = done
			left.Go(func() {
				free <- struct{}{}
				rtt := t.time(ctx, region)
				<-free
				t.mu.Lock()
				before := t.known[region.URL].rtt
				t.known[region.URL] = timed{rtt, now()}
				delete(t.busy, region.URL)
				t.mu.Unlock()
				close(done)
				if !same(before, rtt) {
					result.Lock()
					changed = true
					result.Unlock()
				}
			})
		}
		t.mu.Unlock()
		if others != nil {
			left.Go(func() { <-others })
		}
	}
	left.Wait()
	return changed
}

func same(a, b *int64) bool { return a == b || (a != nil && b != nil && *a == *b) }

// time is the round trip on a connection that is open already, which the first request sees to.
func (t *times) time(ctx context.Context, region relay.Region) *int64 {
	var took time.Duration
	for range 2 {
		began := time.Now()
		if t.ping(ctx, region) != nil {
			return nil
		}
		took = time.Since(began)
	}
	ms := took.Round(time.Millisecond).Milliseconds()
	return &ms
}

func (t *times) ping(ctx context.Context, region relay.Region) error {
	ctx, cancel := context.WithTimeout(ctx, pingFor)
	defer cancel()
	answer, err := t.net.Ask(ctx, http.MethodGet, region.URL+relay.PingPath, region.Pin, "")
	if err == nil && (answer.Status < 200 || answer.Status > 299) {
		err = fmt.Errorf("it answered %d", answer.Status)
	}
	return err
}
