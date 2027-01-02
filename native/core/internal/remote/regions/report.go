package regions

import (
	"maps"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
)

const (
	// Of a day, this many round trips of a region are kept, and this many regions.
	mostSamples = 500
	mostInDay   = 16
	mostPunches = 1_000_000
)

// Punches are the tries of a day to reach another computer without a relay.
type Punches struct {
	Attempts     int64 `json:"attempts"`
	Opened       int64 `json:"opened"`
	Timeout      int64 `json:"failedTimeout,omitzero"`
	SymmetricNAT int64 `json:"failedSymmetricNat,omitzero"`
	UDPBlocked   int64 `json:"failedUdpBlocked,omitzero"`
}

type regionDay struct {
	RTTs     []int64 `json:"rtts"`
	Connects int64   `json:"connects"`
	Failures int64   `json:"failures"`
}

type day struct {
	Day     string                `json:"day"`
	Regions map[string]*regionDay `json:"regions"`
	Punches Punches               `json:"p2p"`
}

// counts is what is kept of the day that is going on and of the one before, which is reported once.
type counts struct {
	Current *day `json:"current"`
	Pending *day `json:"pending"`
	// SentOn is the day on which a report was last sent.
	SentOn *string `json:"sentOn"`
}

// stats counts how the relays did, day by day as the computer's clock has them.
type stats struct {
	mu      sync.Mutex
	counts  counts
	changed func()
}

func today() string { return time.Now().Format(time.DateOnly) }

func dayBefore(day string) string {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 0, -1).Format(time.DateOnly)
}

var dayForm = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// read takes back what was kept.
func (s *stats) read(value js.Value) {
	fields := value.Object()
	if fields == nil {
		return
	}
	s.counts.Current, s.counts.Pending = readDay(fields["current"]), readDay(fields["pending"])
	if sent, _ := fields["sentOn"].String(); dayForm.MatchString(sent) {
		s.counts.SentOn = &sent
	}
}

func readDay(value js.Value) *day {
	fields := value.Object()
	d := &day{Regions: map[string]*regionDay{}}
	d.Day, _ = fields["day"].String()
	if !dayForm.MatchString(d.Day) || !fields["regions"].IsObject() {
		return nil
	}
	for _, member := range head(fields["regions"].Members(), mostInDay) {
		entry := member.Value.Object()
		connects, ok := count(entry["connects"], js.MaxSafe)
		failures, ok2 := count(entry["failures"], js.MaxSafe)
		if !regionID.MatchString(member.Name) || !ok || !ok2 || !entry["rtts"].IsArray() {
			return nil
		}
		region := &regionDay{RTTs: []int64{}, Connects: connects, Failures: failures}
		for _, rtt := range entry["rtts"].Array() {
			if ms, ok := count(rtt, js.MaxSafe); ok {
				region.RTTs = append(region.RTTs, ms)
			}
		}
		region.RTTs = region.RTTs[max(0, len(region.RTTs)-mostSamples):]
		d.Regions[member.Name] = region
	}
	punches := fields.Object("p2p")
	number := func(name string) int64 {
		n, ok := count(punches[name], js.MaxSafe)
		if !ok {
			return 0
		}
		return min(n, mostPunches)
	}
	d.Punches = Punches{number("attempts"), number("opened"), number("failedTimeout"), number("failedSymmetricNat"), number("failedUdpBlocked")}
	d.Punches.level()
	return d
}

// level has no more of the tries end somehow than there were.
func (p *Punches) level() {
	left := p.Attempts
	for _, n := range []*int64{&p.Opened, &p.Timeout, &p.SymmetricNAT, &p.UDPBlocked} {
		*n = min(*n, left)
		left -= *n
	}
}

// roll begins a new day once it is one. What is older than the day before is not reported any more.
func (s *stats) roll() {
	now := today()
	if s.counts.Pending != nil && s.counts.Pending.Day != dayBefore(now) {
		s.counts.Pending = nil
	}
	if current := s.counts.Current; current != nil && current.Day != now {
		s.counts.Current, s.counts.Pending = nil, nil
		if current.Day == dayBefore(now) {
			s.counts.Pending = current
		}
		s.changed()
	}
}

// count has the day's numbers changed.
func (s *stats) count(change func(d *day)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll()
	if s.counts.Current == nil {
		s.counts.Current = &day{Day: today(), Regions: map[string]*regionDay{}}
	}
	change(s.counts.Current)
	s.changed()
}

func (s *stats) region(id string, change func(r *regionDay)) {
	if !regionID.MatchString(id) {
		return
	}
	s.count(func(d *day) {
		region := d.Regions[id]
		if region == nil {
			if len(d.Regions) >= mostInDay {
				return
			}
			region = &regionDay{RTTs: []int64{}}
			d.Regions[id] = region
		}
		change(region)
	})
}

func (s *stats) connected(id string, ok bool) {
	s.region(id, func(r *regionDay) {
		if ok {
			r.Connects++
		} else {
			r.Failures++
		}
	})
}

func (s *stats) took(id string, ms int64) {
	s.region(id, func(r *regionDay) {
		r.RTTs = append(r.RTTs, ms)
		r.RTTs = r.RTTs[max(0, len(r.RTTs)-mostSamples):]
	})
}

func (s *stats) punched(opened bool, reason string) {
	s.count(func(d *day) {
		p := &d.Punches
		if p.Attempts >= mostPunches {
			return
		}
		p.Attempts++
		switch {
		case opened:
			p.Opened++
		case reason == "timeout":
			p.Timeout++
		case reason == "symmetric_nat":
			p.SymmetricNAT++
		case reason == "udp_blocked":
			p.UDPBlocked++
		}
	})
}

// report is what the main relay is told of one day. It names neither host nor device.
type report struct {
	V       int            `json:"v"`
	Day     string         `json:"day"`
	App     string         `json:"app"`
	Regions []regionReport `json:"regions"`
	Punches Punches        `json:"p2p"`
}

type regionReport struct {
	ID string `json:"id"`
	// The median and the 90th of a hundred, nil when the region never answered.
	Median   *int64 `json:"rttMedian"`
	Slow     *int64 `json:"rttP90"`
	Connects int64  `json:"connects"`
	Failures int64  `json:"failures"`
}

// due is the report of the day before, once a day; nil when there is none to send.
func (s *stats) due(app string) *report {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roll()
	pending := s.counts.Pending
	if pending == nil || (s.counts.SentOn != nil && *s.counts.SentOn == today()) {
		return nil
	}
	r := &report{V: 1, Day: pending.Day, App: app, Regions: []regionReport{}, Punches: pending.Punches}
	for _, id := range slices.Sorted(maps.Keys(pending.Regions)) {
		region := pending.Regions[id]
		r.Regions = append(r.Regions, regionReport{id, rank(region.RTTs, 0.5), rank(region.RTTs, 0.9), region.Connects, region.Failures})
	}
	if len(r.Regions) == 0 && r.Punches.Attempts == 0 {
		return nil
	}
	return r
}

// rank is the number that this share of all is not above.
func rank(numbers []int64, share float64) *int64 {
	if len(numbers) == 0 {
		return nil
	}
	sorted := slices.Sorted(slices.Values(numbers))
	return &sorted[max(0, int(math.Ceil(share*float64(len(sorted))))-1)]
}

// sent is called once the report of a day arrived, or never will.
func (s *stats) sent(day string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts.Pending != nil && s.counts.Pending.Day == day {
		s.counts.Pending = nil
	}
	now := today()
	s.counts.SentOn = &now
	s.changed()
}

// kept is what is written to the disk.
func (s *stats) kept() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return js.Value(js.Stringify(struct {
		Version int    `json:"version"`
		Stats   counts `json:"stats"`
	}{1, s.counts}))
}
