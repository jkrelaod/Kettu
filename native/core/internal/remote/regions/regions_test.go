package regions

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/reach/reachtest"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/relays"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

const main = "http://relay.kettu.test"

var (
	seed = []byte(strings.Repeat("s", ed25519.SeedSize))
	keys = map[string]ed25519.PublicKey{"t": ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)}
)

// place is a region of a test's list, at a name under the main relay's domain.
type place struct {
	id, country, group string
	penalty            int
}

func at(id string) string { return "http://" + id + ".kettu.test" }

// sign is a list as the main relay signs it, for a client in China.
func sign(serial int, places ...place) Signed {
	regions := []map[string]any{}
	for _, p := range places {
		regions = append(regions, map[string]any{"id": p.id, "name": strings.ToUpper(p.id), "url": at(p.id),
			"state": "active", "country": p.country, "group": p.group, "penaltyMs": p.penalty})
	}
	payload := relay.Encode([]byte(js.Stringify(map[string]any{"v": 1, "serial": serial, "issuedAt": 1,
		"place": map[string]string{"country": "CN"}, "regions": regions, "stun": []string{"stun.kettu.test:3478"}})))
	return Signed{"t", payload, relay.Encode(ed25519.Sign(ed25519.NewKeyFromSeed(seed), []byte(signedAs+payload)))}
}

// net is the main relay and its regions.
type network struct {
	t  *testing.T
	mu sync.Mutex
	// down are those nobody reaches, and far how long the others take to answer.
	down     map[string]bool
	far      map[string]time.Duration
	features []string
	signed   Signed
	// status is what a report is answered.
	status int
	asked  []string
}

func (n *network) at(address string) http.Handler {
	n.mu.Lock()
	defer n.mu.Unlock()
	name := strings.TrimSuffix(address, ".kettu.test:80")
	if n.down[name] {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		asked := name + request.URL.Path
		switch request.URL.Path {
		case relay.PingPath:
			far := n.far[name]
			n.mu.Unlock()
			time.Sleep(far)
			n.mu.Lock()
			w.WriteHeader(http.StatusNoContent)
			return
		case relay.InfoPath:
			fmt.Fprint(w, js.Stringify(map[string]any{"relay": "kettu", "protocol": 1, "regions": []any{}, "features": n.features}))
		case relay.RegionsPath:
			etag := `"` + n.signed.Signature[:8] + `"`
			if request.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				asked += " not modified"
				break
			}
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, js.Stringify(n.signed))
		case relay.ReportsPath:
			body, _ := io.ReadAll(request.Body)
			asked += " " + request.Header.Get("Authorization") + " " + string(body)
			w.WriteHeader(n.status)
		}
		n.asked = append(n.asked, asked)
	})
}

func (n *network) set(change func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change()
}

func (n *network) took() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	asked := n.asked
	n.asked = nil
	return asked
}

// open is a host's regions, of which `legs` are signed in to.
func (n *network) open(folder string, legs ...relays.Leg) (r *Regions, logged *strings.Builder) {
	net := reachtest.Net(n.at)
	logged = &strings.Builder{}
	r, err := Open(Options{Folder: folder, Main: main, App: "daemon", Keys: keys, Host: "a-host", Net: net,
		Legs: func() []relays.Leg { return legs }, Changed: func() {},
		Log: func(level, text string) { fmt.Fprintln(logged, level, text) }})
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() {
		if err := r.Stop(); err != nil {
			n.t.Error(err)
		}
		net.Rest()
	})
	return r, logged
}

func newNetwork(t *testing.T) *network {
	return &network{t: t, down: map[string]bool{}, far: map[string]time.Duration{}, status: http.StatusNoContent,
		features: []string{relay.RegionsFeature, relay.TokensFeature, relay.ReportsFeature},
		signed: sign(5, place{id: "sh", country: "CN", group: "official"}, place{id: "bj", country: "CN", group: "official"},
			place{id: "gz", country: "CN", group: "official"}, place{id: "hk", country: "HK", group: "official"},
			place{id: "cs", country: "CN", group: "community"})}
}

func ids(regions []relay.Region) string {
	if regions == nil {
		return "nil"
	}
	var ids []string
	for _, region := range regions {
		ids = append(ids, region.ID)
	}
	return strings.Join(ids, " ")
}

func expect(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", what, got, want)
	}
}

const device = "0123456789abcdef0123456789abcdef"

func prefer(signed Signed, ids ...string) js.Value {
	return js.Value(js.Stringify(map[string]any{"type": "relay.prefer", "regions": ids, "list": signed}))
}

func TestVectors(t *testing.T) {
	type regions struct {
		ID  string
		URL string
		Pin string
	}
	var all struct {
		Regions struct {
			Key         struct{ ID, PublicKey string }
			Main        string
			Signed      Signed
			LowerSerial Signed
			List        struct {
				Serial  int64
				Regions []regions
				STUN    []string
			}
			RegionRules struct {
				Signed Signed
				Kept   []string
				STUN   []string
			}
			Refused map[string]Signed
		}
		Report struct {
			RTTs []int64
			Body struct {
				Regions []struct{ RTTMedian, RTTP90 *int64 }
			}
		}
	}
	vectors.Read(t, "relay", &all)
	v := all.Regions
	// The project's own relay takes only the keys that are built in.
	more := v.Key.ID + "=" + v.Key.PublicKey
	expect(t, "keys of the project's relay", len(Keys(v.Main, more)), 2)
	keys := Keys("https://relay.example", more)
	expect(t, "keys of another", len(keys), 3)
	list := v.Signed.verify(v.Main, keys)
	if list == nil {
		t.Fatal("the list does not verify")
	}
	var got []regions
	for _, region := range list.Regions {
		got = append(got, regions{region.ID, region.URL, region.Pin})
	}
	expect(t, "serial", list.Serial, v.List.Serial)
	expect(t, "regions", got, v.List.Regions)
	expect(t, "stun", list.STUN, v.List.STUN)
	if list := v.LowerSerial.verify(v.Main, keys); list == nil || list.Serial >= v.List.Serial {
		t.Error("the older list is not read")
	}
	rules := v.RegionRules.Signed.verify(v.Main, keys)
	var kept []string
	for _, region := range rules.Regions {
		kept = append(kept, region.ID)
	}
	expect(t, "regions kept", kept, v.RegionRules.Kept)
	expect(t, "stun kept", rules.STUN, v.RegionRules.STUN)
	for why, signed := range v.Refused {
		if signed.verify(v.Main, keys) != nil {
			t.Error(why, "is taken")
		}
	}
	first := all.Report.Body.Regions[0]
	expect(t, "median", *rank(all.Report.RTTs, 0.5), *first.RTTMedian)
	expect(t, "90th", *rank(all.Report.RTTs, 0.9), *first.RTTP90)
}

func TestChoosesRegions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		for i, name := range []string{"sh", "bj", "gz", "hk", "cs"} {
			n.far[name] = time.Duration(100-10*i) * time.Millisecond
		}
		folder := t.TempDir()
		r, _ := n.open(folder)
		expect(t, "before it is known", ids(r.Official())+"|"+ids(r.Community()), "|main")
		r.SetAccess(Access{SignedIn: true, On: true})
		time.Sleep(time.Minute)
		// The account's own token goes to no region.
		expect(t, "without a token", ids(r.Official())+"|"+ids(r.Community()), "|main")
		r.SetAccess(Access{SignedIn: true, Token: "token", On: true})
		// The two nearest here, and one abroad.
		expect(t, "with a token", ids(r.Official())+"|"+ids(r.Community()), "gz bj hk|main cs")
		expect(t, "asked", n.took(), []string{"relay/v1", "relay/v1/regions"})
		expect(t, "stun", r.STUN(), []string{"stun.kettu.test:3478"})
		// Ten minutes later there is nothing new.
		time.Sleep(10 * time.Minute)
		expect(t, "asked again", n.took(), []string{"relay/v1", "relay/v1/regions not modified"})
		if err := r.Stop(); err != nil {
			t.Fatal(err)
		}

		// What is kept holds without the network, but for how far they are.
		n.set(func() { n.down["relay"] = true })
		r, _ = n.open(folder)
		r.SetAccess(Access{SignedIn: true, Token: "token", On: true})
		if got := strings.Fields(ids(r.Official())); len(got) != 3 || got[2] != "hk" {
			t.Error("kept:", got)
		}

		// A relay that takes the account's token everywhere names its regions itself.
		n.set(func() { n.down["relay"], n.features = false, nil })
		r, _ = n.open(t.TempDir())
		r.SetAccess(Access{SignedIn: true, On: true})
		time.Sleep(time.Minute)
		expect(t, "of an older relay", ids(r.Community()), "nil")
	})
}

func TestReadsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		r, logged := n.open(t.TempDir())
		r.SetAccess(Access{SignedIn: true, Token: "token", On: true})
		time.Sleep(20 * time.Second)
		n.took()
		r.Failed() // It was just read.
		time.Sleep(20 * time.Second)
		expect(t, "asked too soon", len(n.took()), 0)
		r.Failed()
		time.Sleep(time.Second)
		expect(t, "after a failure", n.took(), []string{"relay/v1/regions not modified"})
		n.set(func() { n.signed = sign(6, place{id: "hk", country: "HK", group: "official"}) })
		r.Drained()
		time.Sleep(time.Second)
		expect(t, "after a drain", n.took(), []string{"relay/v1/regions"})
		expect(t, "regions", ids(r.Official()), "hk")

		// Any region passes the list on while the main relay is away.
		n.set(func() {
			n.down["relay"] = true
			n.signed = sign(7, place{id: "sh", country: "CN", group: "official"})
		})
		r.Net.Rest()
		r.Drained()
		time.Sleep(time.Second)
		expect(t, "asked elsewhere", n.took(), []string{"hk/v1/regions"})
		expect(t, "regions", ids(r.Official()), "sh")

		// An old list and a forged one change nothing.
		for _, signed := range []Signed{sign(6), {"t", sign(8).Payload, sign(7).Signature}} {
			n.set(func() { n.down["relay"], n.signed = false, signed })
			logged.Reset()
			r.Drained()
			time.Sleep(time.Second)
			expect(t, "regions", ids(r.Official()), "sh")
			if logged.Len() == 0 {
				t.Error("it says nothing of a bad list")
			}
		}
		// It tries again soon.
		n.set(func() { n.signed = sign(9) })
		time.Sleep(2 * time.Minute)
		expect(t, "regions", ids(r.Official()), "")
	})
}

func TestPreferences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		folder := t.TempDir()
		r, logged := n.open(folder)
		access := Access{SignedIn: true, Token: "token", On: true}
		r.SetAccess(access)
		synctest.Wait()
		own := ids(r.Official())
		r.Prefers(device, prefer(sign(5, place{id: "us", country: "US", group: "official"}), "us", "us"))
		expect(t, "regions", ids(r.Official()), own+" us")
		expect(t, "group", r.Group(at("us")), relay.Official)

		// It may name no more than two, and only from a list that verifies and is not an old one.
		r.Prefers(device, prefer(sign(5), "a", "b", "c"))
		r.Prefers(device, prefer(Signed{"t", sign(5).Payload, sign(4).Signature}, "sh"))
		r.Prefers(device, prefer(sign(4, place{id: "de", country: "DE", group: "official"}), "de"))
		expect(t, "regions", ids(r.Official()), own+" us")
		expect(t, "logged", strings.Count(logged.String(), "\n"), 2)

		// It is kept for 30 days after the device was here.
		time.Sleep(29 * 24 * time.Hour)
		r.Seen(device)
		if err := r.Stop(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(29 * 24 * time.Hour)
		r, _ = n.open(folder)
		r.SetAccess(access)
		synctest.Wait()
		expect(t, "kept", ids(r.Official()), own+" us")
		time.Sleep(2 * 24 * time.Hour)
		expect(t, "after 30 days", ids(r.Official()), own)

		// A newer list may not have the region any more that a device found in an old one.
		r.Prefers(device, prefer(sign(5, place{id: "us", country: "US", group: "official"}), "us"))
		n.set(func() { n.signed = sign(6, place{id: "sh", country: "CN", group: "official"}) })
		r.Drained()
		synctest.Wait()
		expect(t, "after a newer list", ids(r.Official()), "sh")
	})
}

func TestTellsDevices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		ms := int64(12)
		r, _ := n.open(t.TempDir(), relays.Leg{Region: relay.Region{ID: "sh", URL: at("sh")}, RTT: &ms},
			relays.Leg{Region: relay.Region{ID: "main", URL: main}})
		if r.Offered() || r.List().What != "" {
			t.Error("there is no list yet")
		}
		r.SetAccess(Access{SignedIn: true, Token: "token", On: true})
		time.Sleep(time.Second)
		told := r.List()
		expect(t, "message", string(told.Message), `{"type":"relay.regions","list":`+js.Stringify(n.signed)+
			`,"regions":[{"id":"sh","rtt":12},{"id":"main","rtt":null}]}`)
		expect(t, "times", told.Times, "12 null")
		shown := r.Available([]relays.Status{{Region: relay.Region{ID: "sh", URL: at("sh")}, Connection: relays.Connection{State: relays.Connected}, RTT: &ms}})
		var states []string
		for _, s := range shown {
			states = append(states, s.ID+" "+s.Connection.State)
		}
		expect(t, "shown", states, []string{"main standby", "sh connected", "bj standby", "gz standby", "hk standby", "cs standby"})
	})
}

func TestReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		r, _ := n.open(t.TempDir())
		r.SetAccess(Access{SignedIn: true, Token: "token", On: true})
		synctest.Wait()
		r.Connected(relay.Region{ID: "sh", URL: at("sh")}, true)
		r.Connected(relay.Region{URL: main}, false)
		for ms := range int64(10) {
			r.Measured(relay.Region{ID: "sh", URL: at("sh")}, ms)
		}
		r.Punched(false, "timeout")
		day := today()
		n.took()
		reports := func(days int) (sent []string) {
			time.Sleep(time.Duration(days) * 24 * time.Hour)
			return slices.DeleteFunc(n.took(), func(asked string) bool { return !strings.HasPrefix(asked, "relay/v1/reports") })
		}
		n.set(func() { n.status = http.StatusServiceUnavailable })
		time.Sleep(time.Hour) // The day may end at this very moment.
		if sent := reports(1); len(sent) == 0 {
			t.Error("no report was sent")
		}
		// It is sent until the relay takes it, and no more after that.
		n.set(func() { n.status = http.StatusNoContent })
		time.Sleep(time.Hour)
		sent := reports(0)
		expect(t, "reports", sent, []string{"relay/v1/reports Bearer token " +
			`{"v":1,"day":"` + day + `","app":"daemon","regions":[{"id":"main","rttMedian":null,"rttP90":null,"connects":0,"failures":1},` +
			`{"id":"sh","rttMedian":4,"rttP90":8,"connects":1,"failures":0}],"p2p":{"attempts":1,"opened":0,"failedTimeout":1}}`})
		expect(t, "later", len(reports(3)), 0)
	})
}

func TestMeasures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNetwork(t)
		n.far["sh"] = 30 * time.Millisecond
		r, _ := n.open(t.TempDir())
		r.SetAccess(Access{SignedIn: true, Token: "token"})
		time.Sleep(time.Minute)
		if r.times.of(at("sh")) != nil || r.STUN() != nil {
			t.Error("the relays are not to be used")
		}
		// Who asks for it waits for all of them.
		r.Measure(context.Background())
		expect(t, "round trip", *r.times.of(at("sh")), int64(30))
		n.set(func() { n.down["sh"] = true })
		r.Net.Rest()
		r.Measure(context.Background())
		if r.times.of(at("sh")) != nil {
			t.Error("a region that is away has a round trip")
		}
	})
}
