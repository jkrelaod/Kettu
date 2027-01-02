package regions

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/later"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/relays"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
)

const (
	// readEvery is how often the main relay is asked for its list, and for what it offers.
	readEvery = 10 * time.Minute
	// readGap is the least time between two reads, unless a relay is being emptied. After a read that
	// failed the next follows that soon, and then each after twice the time.
	readGap = 30 * time.Second
	askFor  = 15 * time.Second

	// What a device prefers is kept this long after it was last here, and for this many devices.
	keepFor     = 30 * 24 * time.Hour
	mostDevices = 64
	// mostPreferred is how many regions a device names.
	mostPreferred = 2
)

// Options are what the regions of a host work with.
type Options struct {
	// Folder is where the remote connection keeps its files.
	Folder string
	// Main is the origin of the main relay.
	Main string
	// App is what a report says it is from: desktop or daemon.
	App string
	// Keys are those a list may be signed with.
	Keys map[string]ed25519.PublicKey
	// Host is what the relays know this computer as.
	Host string
	Net  *reach.Net
	// Legs are the relays this computer is signed in to.
	Legs func() []relays.Leg
	// Changed is called when there may be others to sign in to, or something else to tell a device or to
	// show. It is not called for every new round trip of a relay that is signed in to.
	Changed func()
	Log     state.Log
}

// Access is what the relays may be used with.
type Access struct {
	// SignedIn is for a computer with an account.
	SignedIn bool
	// Token is for any relay, and "" while there is only the one of the account.
	Token string
	// On tells whether the owner wants the relays used.
	On bool
}

// preference is the regions a device is close to.
type preference struct {
	device string
	seen   time.Time
	ids    []string
	signed Signed
	// serial is its list's, and regions are what that says of them.
	serial  int64
	regions []Region
}

type listed struct {
	Region
	serial int64
}

// Regions are the regions of the main relay, as a host knows them.
type Regions struct {
	Options
	times times
	stats stats

	listFile, preferencesFile, statsFile *state.File

	// reading is taken by the one who asks the main relay.
	reading chan struct{}
	// wake has the next read come now.
	wake chan struct{}

	mu     later.Mutex
	access Access
	// ctx is for what goes on while there is an account, which stop ends.
	ctx     context.Context
	stop    context.CancelFunc
	stopped bool
	// info is what the main relay offers, nil until it said so.
	info   *relay.Info
	infoAt time.Time
	// began and ended are of the last read.
	began, ended time.Time
	list         *List
	signed       Signed
	etag         string
	// serial is the newest seen. A list below it is an old one.
	serial int64
	// known are the regions of every list that verified, by origin.
	known       map[string]listed
	preferences []*preference
}

// Open reads what is kept. Nothing is asked for before SetAccess.
func Open(options Options) (*Regions, error) {
	r := &Regions{Options: options, times: newTimes(options.Net), reading: make(chan struct{}, 1),
		wake: make(chan struct{}, 1), serial: -1, known: map[string]listed{}}
	var err, err2, err3 error
	open := func(name string, data func() any, read func(js.Object) string) (*state.File, error) {
		return state.Open(filepath.Join(options.Folder, name), options.Log, data, read)
	}
	r.listFile, err = open("relay-regions.json", r.keptList, func(fields js.Object) string {
		r.readList(fields.Object("saved"))
		return ""
	})
	r.preferencesFile, err2 = open("relay-preferences.json", r.keptPreferences, func(fields js.Object) string {
		r.readPreferences(fields["devices"])
		return ""
	})
	r.statsFile, err3 = open("relay-stats.json", r.stats.kept, func(fields js.Object) string {
		r.stats.read(fields["stats"])
		return ""
	})
	if err := errors.Join(err, err2, err3); err != nil {
		return nil, err
	}
	// Each of a computer's relays is timed every half minute.
	r.statsFile.Wait, r.statsFile.Compact = 5*time.Minute, true
	r.preferencesFile.Wait = 30 * time.Second
	r.stats.changed = r.statsFile.Changed
	return r, nil
}

func (r *Regions) readList(saved js.Object) {
	signed, ok := readSigned(saved["signed"])
	serial, ok2 := saved["serial"].SafeInteger()
	if !ok || !ok2 || !(saved["etag"].IsNull() || saved["etag"].IsString()) {
		return
	}
	r.serial = max(r.serial, serial)
	if list := signed.verify(r.Main, r.Keys); list != nil && r.takes(list) {
		r.list, r.signed = list, signed
		r.etag, _ = saved["etag"].String()
	}
}

func (r *Regions) keptList() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	type saved struct {
		Signed Signed  `json:"signed"`
		ETag   *string `json:"etag"`
		Serial int64   `json:"serial"`
	}
	file := struct {
		Version int    `json:"version"`
		Saved   *saved `json:"saved"`
	}{Version: 1}
	if r.list != nil {
		file.Saved = &saved{Signed: r.signed, Serial: r.list.Serial}
		if etag := r.etag; etag != "" {
			file.Saved.ETag = &etag
		}
	}
	return file
}

// takes tells whether a list that verified is not an old one, and remembers its regions.
func (r *Regions) takes(list *List) bool {
	if list.Serial < r.serial {
		return false
	}
	r.serial = list.Serial
	r.remember(list)
	return true
}

func (r *Regions) remember(list *List) {
	for _, region := range list.Regions {
		if known, ok := r.known[region.URL]; !ok || list.Serial >= known.serial {
			r.known[region.URL] = listed{region, list.Serial}
		}
	}
}

var deviceID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type keptPreference struct {
	SeenAt int64    `json:"seenAt"`
	IDs    []string `json:"ids"`
	List   Signed   `json:"list"`
}

func (r *Regions) readPreferences(devices js.Value) {
	for _, member := range devices.Members() {
		fields := member.Value.Object()
		seen, ok := fields["seenAt"].SafeInteger()
		signed, ok2 := readSigned(fields["list"])
		ids, ok3 := texts(fields["ids"])
		if !deviceID.MatchString(member.Name) || !ok || !ok2 || !ok3 {
			continue
		}
		// It verified when it came, which is checked again rather than trusted.
		if list := signed.verify(r.Main, r.Keys); list != nil {
			p := &preference{device: member.Name, seen: time.UnixMilli(seen), ids: head(ids, mostPreferred), signed: signed}
			p.take(list)
			r.serial = max(r.serial, list.Serial)
			r.remember(list)
			r.preferences = append(r.preferences, p)
		}
	}
	r.prune()
}

func texts(value js.Value) (texts []string, ok bool) {
	for _, entry := range value.Array() {
		text, ok := entry.String()
		if !ok {
			return nil, false
		}
		texts = append(texts, text)
	}
	return texts, value.IsArray()
}

func (r *Regions) keptPreferences() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	devices := make(map[string]keptPreference, len(r.preferences))
	for _, p := range r.preferences {
		devices[p.device] = keptPreference{p.seen.UnixMilli(), p.ids, p.signed}
	}
	return struct {
		Version int                       `json:"version"`
		Devices map[string]keptPreference `json:"devices"`
	}{1, devices}
}

func (p *preference) take(list *List) {
	p.serial = list.Serial
	for _, id := range p.ids {
		if at := slices.IndexFunc(list.Regions, func(r Region) bool { return r.ID == id }); at >= 0 && !list.Regions[at].Probe {
			p.regions = append(p.regions, list.Regions[at])
		}
	}
}

// prune forgets the devices that were not here for long, and tells whether there were any.
func (r *Regions) prune() bool {
	before := len(r.preferences)
	slices.SortStableFunc(r.preferences, func(a, b *preference) int { return b.seen.Compare(a.seen) })
	r.preferences = slices.DeleteFunc(head(r.preferences, mostDevices), func(p *preference) bool {
		return time.Since(p.seen) > keepFor
	})
	return len(r.preferences) != before
}

// SetAccess is called with what the relays may be used with now.
func (r *Regions) SetAccess(access Access) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || access == r.access {
		return
	}
	before := r.access
	r.access = access
	switch {
	case access.SignedIn && r.stop == nil:
		r.ctx, r.stop = context.WithCancel(context.Background())
		go r.run(r.ctx)
	case !access.SignedIn && r.stop != nil:
		r.stop()
		r.stop = nil
	case access.On && !before.On:
		r.wakeUp()
	}
	r.mu.Then(r.Changed)
}

// Stop ends it all and writes what is kept.
func (r *Regions) Stop() error {
	r.mu.Lock()
	r.stopped = true
	if r.stop != nil {
		r.stop()
	}
	r.mu.Forget()
	r.mu.Unlock()
	return errors.Join(r.listFile.Flush(), r.preferencesFile.Flush(), r.statsFile.Flush())
}

func (r *Regions) wakeUp() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Failed is for a relay that was not reached: maybe there are others now.
func (r *Regions) Failed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.began) >= readGap {
		r.wakeUp()
	}
}

// Drained is for a relay that is being emptied, which the list does not have any more.
func (r *Regions) Drained() { r.wakeUp() }

// run reads the list now and then while the relays may be used.
func (r *Regions) run(ctx context.Context) {
	failed := 0
	for {
		select {
		case <-r.wake: // It is about to be done.
		default:
		}
		wait := readEvery
		if r.read(ctx) {
			failed = 0
		} else {
			wait = min(wait, readGap<<min(failed, 10))
			failed++
		}
		if ctx.Err() != nil {
			return
		}
		r.mu.Lock()
		if r.prune() {
			r.preferencesFile.Changed()
			r.mu.Then(r.Changed)
		}
		on := r.access.On
		r.mu.Unlock()
		if on {
			go r.measure(ctx, false)
		}
		r.report(ctx)
		select {
		case <-time.After(wait):
		case <-r.wake:
		case <-ctx.Done():
			return
		}
	}
}

// read asks the main relay for what it offers and for its list, or waits for the one who is at it. It
// tells whether that went well.
func (r *Regions) read(ctx context.Context) bool {
	asked := time.Now()
	select {
	case r.reading <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	defer func() { <-r.reading }()
	r.mu.Lock()
	joined, info := r.ended.After(asked), r.info
	if !joined {
		r.began = asked
	}
	old := info == nil || time.Since(r.infoAt) >= readEvery
	r.mu.Unlock()
	if joined {
		return true
	}
	ok := true
	if old {
		ok = r.readInfo(ctx)
	}
	r.mu.Lock()
	lists := r.list != nil || r.info != nil && slices.Contains(r.info.Features, relay.RegionsFeature)
	r.mu.Unlock()
	if lists {
		if err := r.fetch(ctx); err != nil && ctx.Err() == nil {
			// The list there is stays.
			r.Log("warn", "Cannot read the relay regions: "+err.Error())
			ok = false
		}
	}
	r.mu.Lock()
	r.ended = time.Now()
	r.mu.Unlock()
	return ok
}

func (r *Regions) readInfo(ctx context.Context) bool {
	info, err := r.Net.Info(ctx, r.Main, "")
	if err != nil {
		if ctx.Err() == nil {
			r.Log("warn", "Cannot read the main relay: "+err.Error())
		}
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.info == nil || !slices.Equal(r.info.Features, info.Features) {
		r.mu.Then(r.Changed)
	}
	r.info, r.infoAt = info, now()
	return true
}

// fetch reads the list from the main relay, or else from one of its regions: it is signed, so any of
// them can pass it on.
func (r *Regions) fetch(ctx context.Context) error {
	r.mu.Lock()
	etag := r.etag
	var others []Region
	if r.list != nil {
		others = slices.DeleteFunc(slices.Clone(r.list.Regions), func(region Region) bool {
			return region.Probe || region.URL == r.Main
		})
	}
	r.mu.Unlock()
	err := r.fetchFrom(ctx, Region{Region: relay.Region{URL: r.Main}}, etag)
	if err == nil {
		return nil
	}
	slices.SortStableFunc(others, func(a, b Region) int { return sooner(r.times.of(a.URL), r.times.of(b.URL)) })
	for _, other := range others {
		if ctx.Err() == nil && r.fetchFrom(ctx, other, "") == nil {
			return nil
		}
	}
	return err
}

// sooner has the shorter round trip first, and those that are not known last.
func sooner(a, b *int64) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return cmp.Compare(*a, *b)
}

func (r *Regions) fetchFrom(ctx context.Context, from Region, etag string) error {
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	var header []string
	if etag != "" {
		header = []string{"If-None-Match", etag}
	}
	answer, err := r.Net.Ask(ctx, http.MethodGet, from.URL+relay.RegionsPath, from.Pin, "", header...)
	if err != nil {
		return err
	}
	if answer.Status == http.StatusNotModified {
		return nil
	}
	if answer.Status != http.StatusOK {
		return fmt.Errorf("it answered %d", answer.Status)
	}
	var list *List
	value, _ := js.Parse(answer.Body)
	signed, ok := readSigned(value)
	if ok {
		list = signed.verify(r.Main, r.Keys)
	}
	if list == nil {
		return errors.New("the list does not verify")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if newest := r.serial; !r.takes(list) {
		return fmt.Errorf("its serial %d is below %d", list.Serial, newest)
	}
	same := r.list != nil && signed.Payload == r.signed.Payload && signed.Signature == r.signed.Signature
	r.list, r.signed = list, signed
	switch {
	case from.URL == r.Main:
		r.etag = answer.Header.Get("ETag")
	case !same:
		r.etag = "" // It is the main relay's, of the list before.
	}
	r.listFile.Changed()
	if !same {
		r.mu.Then(r.Changed)
		if r.access.On && r.stop != nil {
			go r.measure(r.ctx, true)
		}
	}
	return nil
}

// measure times the way to the main relay and every region of the list, or only to those not timed for
// long.
func (r *Regions) measure(ctx context.Context, all bool) {
	r.mu.Lock()
	var regions []relay.Region
	if r.list != nil {
		for _, region := range r.list.Regions {
			regions = append(regions, region.Region)
		}
		if !slices.ContainsFunc(regions, func(region relay.Region) bool { return region.URL == r.Main }) {
			regions = append(regions, relay.Region{ID: "main", URL: r.Main})
		}
	}
	r.mu.Unlock()
	if r.times.measure(ctx, regions, all) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.stopped {
			r.mu.Then(r.Changed)
		}
	}
}

// Measure reads the list and times the way to every region, because the owner asks for it. It returns
// once that is done.
func (r *Regions) Measure(ctx context.Context) {
	r.mu.Lock()
	uses := r.stop != nil
	r.mu.Unlock()
	if uses {
		r.read(ctx)
		r.measure(ctx, true)
	}
}

// Official are the regions to sign in to that the account pays for.
func (r *Regions) Official() []relay.Region {
	rtt := r.rtt()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.access.Token == "" || r.list == nil {
		return []relay.Region{}
	}
	return r.list.pick(r.Main, r.Host, relay.Official, r.preferred(), rtt)
}

// Community are the main relay and the regions of the community to sign in to; nil for those the main
// relay names to everyone.
func (r *Regions) Community() []relay.Region {
	rtt := r.rtt()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.access.Token == "" {
		// The account's own token is for the main relay alone, unless that has no other.
		if r.info == nil || slices.Contains(r.info.Features, relay.TokensFeature) {
			return []relay.Region{{ID: "main", URL: r.Main}}
		}
		return nil
	}
	if r.list == nil {
		return nil
	}
	return r.list.pick(r.Main, r.Host, relay.Community, r.preferred(), rtt)
}

// preferred are the regions of the devices, of the one here last first.
func (r *Regions) preferred() (regions []Region) {
	slices.SortStableFunc(r.preferences, func(a, b *preference) int { return b.seen.Compare(a.seen) })
	for _, p := range r.preferences {
		for _, id := range p.ids {
			is := func(region Region) bool { return region.ID == id && !region.Probe }
			// The host's own list knows best, also of a region that moved since.
			if at := slices.IndexFunc(r.list.Regions, is); at >= 0 {
				regions = append(regions, r.list.Regions[at])
			} else if at := slices.IndexFunc(p.regions, is); at >= 0 && p.serial >= r.serial {
				regions = append(regions, p.regions[at])
			}
		}
	}
	return regions
}

// rtt gives the round trip to a relay: of the connection to it, or else as it was timed.
func (r *Regions) rtt() func(origin string) *int64 {
	legs := r.Legs()
	return func(origin string) *int64 {
		for _, leg := range legs {
			if leg.URL == origin && leg.RTT != nil {
				return leg.RTT
			}
		}
		return r.times.of(origin)
	}
}

// Group is the group of the relay at an origin, and "" for the main one or one that is not known.
func (r *Regions) Group(origin string) relay.Group {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.group(origin)
}

func (r *Regions) group(origin string) relay.Group {
	if region, ok := r.known[origin]; ok && origin != r.Main {
		return GroupOf(region.Region.Region)
	}
	return ""
}

// Offered tells whether devices hear of the regions.
func (r *Regions) Offered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.list != nil
}

// List is what devices hear of the relays this computer is signed in to.
func (r *Regions) List() server.Told {
	var legs []leg
	for _, l := range r.Legs() {
		if !slices.ContainsFunc(legs, func(other leg) bool { return other.region.ID == l.ID }) {
			legs = append(legs, leg{l.Region, l.RTT})
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil {
		return server.Told{}
	}
	legs = fewer(legs, r.Main, func(region relay.Region) relay.Group {
		return cmp.Or(region.Group, r.group(region.URL))
	})
	type told struct {
		ID  string `json:"id"`
		RTT *int64 `json:"rtt"`
	}
	regions := make([]told, len(legs))
	what := []string{r.signed.Payload, r.signed.Signature}
	var times []string
	for i, leg := range legs {
		regions[i] = told{leg.region.ID, leg.rtt}
		what, times = append(what, leg.region.ID), append(times, leg.written())
	}
	return server.Told{
		Message: js.Value(js.Stringify(struct {
			Type    string `json:"type"`
			List    Signed `json:"list"`
			Regions []told `json:"regions"`
		}{"relay.regions", r.signed, regions})),
		What: strings.Join(what, " "), Times: strings.Join(times, " "),
	}
}

// Prefers takes the regions a device is close to, when the list it names them from verifies.
func (r *Regions) Prefers(device string, message js.Value) {
	fields := message.Object()
	signed, ok := readSigned(fields["list"])
	ids, ok2 := texts(fields["regions"])
	if !ok || !ok2 || len(ids) > mostPreferred || slices.ContainsFunc(ids, func(id string) bool { return !regionID.MatchString(id) }) {
		return
	}
	list := signed.verify(r.Main, r.Keys)
	if list == nil {
		r.Log("warn", "Device "+device+" sent a region list that does not verify")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if newest := r.serial; !r.takes(list) {
		r.mu.Then(func() {
			r.Log("info", fmt.Sprintf("Device %s sent a stale region list (serial %d < %d); ignoring", device, list.Serial, newest))
		})
		return
	}
	if r.list != nil && list.Serial > r.list.Serial && time.Since(r.began) >= readGap {
		r.wakeUp() // There is a newer one for here too.
	}
	p := &preference{device: device, seen: now(), ids: slices.Compact(ids), signed: signed}
	p.take(list)
	r.preferences = append(slices.DeleteFunc(r.preferences, func(p *preference) bool { return p.device == device }), p)
	r.prune()
	r.preferencesFile.Changed()
	r.mu.Then(r.Changed)
}

// Seen is for a device that connected.
func (r *Regions) Seen(device string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at := slices.IndexFunc(r.preferences, func(p *preference) bool { return p.device == device }); at >= 0 {
		r.preferences[at].seen = now()
		r.preferencesFile.Changed()
	}
}

// Standby is the state of a region that is not signed in to.
const Standby = "standby"

// Shown is a region as the app shows it.
type Shown struct {
	relay.Region
	Connection relays.Connection `json:"connection"`
	// RTT is in milliseconds, nil while it is not known.
	RTT *int64 `json:"rtt"`
}

// Available is every region there is, those included that are not signed in to. status is how the others
// are doing.
func (r *Regions) Available(status []relays.Status) []Shown {
	timed := r.rtt()
	r.mu.Lock()
	defer r.mu.Unlock()
	shown := make([]Shown, 0, len(status))
	add := func(region relay.Region, group relay.Group) {
		if slices.ContainsFunc(shown, func(s Shown) bool { return s.URL == region.URL || s.ID == region.ID }) {
			return
		}
		one := Shown{Region: region, Connection: relays.Connection{State: Standby}, RTT: timed(region.URL)}
		// The app needs no more of it.
		one.Group, one.Pin, one.Bulk = group, "", false
		if at := slices.IndexFunc(status, func(s relays.Status) bool { return s.URL == region.URL }); at >= 0 {
			one.Connection = status[at].Connection
			if region.URL == r.Main {
				one.Name = cmp.Or(one.Name, status[at].Name)
				if one.Names == nil {
					one.Names = status[at].Names
				}
			}
		}
		shown = append(shown, one)
	}
	if r.list != nil {
		main := relay.Region{ID: "main", URL: r.Main}
		if at := slices.IndexFunc(r.list.Regions, func(region Region) bool { return region.URL == r.Main }); at >= 0 {
			main = r.list.Regions[at].Region
		} else if at := slices.IndexFunc(status, func(s relays.Status) bool { return s.URL == r.Main }); at >= 0 {
			main = status[at].Region
		}
		add(main, "")
		for _, region := range r.list.Regions {
			if !region.Probe {
				add(region.Region, GroupOf(region.Region))
			}
		}
	}
	// A device may have asked for one that this computer's own list does not have.
	for _, s := range status {
		add(s.Region, cmp.Or(s.Group, r.group(s.URL)))
	}
	return shown
}

// STUN are the servers that tell this computer its address, as host:port.
func (r *Regions) STUN() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil || !r.uses() {
		return nil
	}
	return r.list.STUN
}

func (r *Regions) uses() bool { return r.stop != nil && !r.stopped && r.access.On }

// id is what a report names a relay.
func (r *Regions) id(region relay.Region) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.known[region.URL]; ok {
		return known.ID
	}
	if region.ID == "" && region.URL == r.Main {
		return "main"
	}
	return region.ID
}

// Connected counts a try to sign in to a relay.
func (r *Regions) Connected(region relay.Region, ok bool) { r.stats.connected(r.id(region), ok) }

// Measured counts a round trip on the connection to a relay.
func (r *Regions) Measured(region relay.Region, ms int64) { r.stats.took(r.id(region), ms) }

// Punched counts a try to reach a device without a relay.
func (r *Regions) Punched(opened bool, reason string) {
	r.mu.Lock()
	uses := r.uses()
	r.mu.Unlock()
	if uses {
		r.stats.punched(opened, reason)
	}
}

// report sends the numbers of the day before, once a day.
func (r *Regions) report(ctx context.Context) {
	r.mu.Lock()
	token := r.access.Token
	takes := r.access.On && token != "" && r.info != nil && slices.Contains(r.info.Features, relay.ReportsFeature)
	r.mu.Unlock()
	if !takes {
		return
	}
	report := r.stats.due(r.App)
	if report == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	answer, err := r.Net.Ask(ctx, http.MethodPost, r.Main+relay.ReportsPath, "", js.Stringify(report),
		"Authorization", "Bearer "+token, "Content-Type", "application/json")
	if err != nil {
		if ctx.Err() == nil {
			r.Log("warn", "Cannot send the round trip report: "+err.Error())
		}
		return
	}
	// One that the relay will never take is not sent again.
	if answer.Status < 500 && answer.Status != http.StatusUnauthorized && answer.Status != http.StatusTooManyRequests {
		r.stats.sent(report.Day)
	}
	if answer.Status >= 300 {
		r.Log("warn", fmt.Sprintf("The relay took no round trip report: it answered %d", answer.Status))
	}
}
