package regions

import (
	"cmp"
	"slices"
	"strconv"
	"unicode/utf16"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// A host signs in to this many regions of its own list, and to one more in another country.
	ownRegions = 2
	abroad     = 1

	// Below sweetSpot, a round trip more or less hardly matters.
	sweetSpot = 150
	slope     = 0.35
)

// Effective is how much a round trip of this many milliseconds is felt.
func Effective(ms float64) float64 {
	ms = max(0, ms)
	return min(ms, sweetSpot)*slope + max(0, ms-sweetSpot)
}

// spread is a number below 16 for this host and region. It has the hosts of one place choose different
// ones of the regions that are as good.
func spread(host, region string) int64 {
	if host == "" {
		return 0
	}
	hash := uint32(0x811c9dc5)
	for _, unit := range utf16.Encode([]rune(host + ":" + region)) {
		hash = (hash ^ uint32(unit)) * 0x01000193
	}
	return int64(hash % 16)
}

// GroupOf is the group of a region, whose list may not say it. The main relay is in none.
func GroupOf(region relay.Region) relay.Group {
	switch {
	case region.ID == "main":
		return ""
	case region.Group == "":
		return relay.Community
	}
	return region.Group
}

// candidate is a region with what speaks for it.
type candidate struct {
	*Region
	order int
	// known tells whether the round trip is, which score then is made of.
	known bool
	score float64
	// place stands in for it, by where the list has the region.
	place int64
}

func better(a, b candidate) int {
	switch {
	case a.known && !b.known:
		return -1
	case !a.known && b.known:
		return 1
	case a.known && a.score != b.score:
		return cmp.Compare(a.score, b.score)
	}
	return cmp.Or(cmp.Compare(a.Penalty, b.Penalty), cmp.Compare(a.place, b.place), cmp.Compare(a.order, b.order))
}

// pick is which regions of a group a host signs in to: the best of its own list, those in its country
// first; one abroad, for when the way out of the country is better from there; and those its devices
// prefer. The community's have the main relay before them.
func (l *List) pick(main, host string, group relay.Group, preferred []Region, rtt func(origin string) *int64) []relay.Region {
	picked := make([]relay.Region, 0, relay.MaxRegions)
	if group == relay.Community {
		first := relay.Region{ID: "main", URL: main}
		if at := slices.IndexFunc(l.Regions, func(r Region) bool { return r.URL == main }); at >= 0 {
			first.ID = l.Regions[at].ID
		}
		picked = append(picked, first)
	}
	usable := func(region *Region) bool {
		return !region.Probe && region.URL != main && GroupOf(region.Region) == group &&
			!slices.ContainsFunc(picked, func(kept relay.Region) bool { return kept.URL == region.URL || kept.ID == region.ID })
	}
	var own []candidate
	for i := range l.Regions {
		region := &l.Regions[i]
		if !usable(region) {
			continue
		}
		c := candidate{Region: region, order: i, place: int64(i)*4 + spread(host, region.ID)}
		if ms := rtt(region.URL); ms != nil {
			c.known = true
			c.score = Effective(float64(*ms)) + float64(region.Penalty) + float64(spread(host, region.ID))
		}
		own = append(own, c)
	}
	slices.SortFunc(own, better)
	// take picks up to `most` of them for which `from` is true.
	take := func(most int, from func(c candidate) bool) (taken int) {
		for _, c := range own {
			if taken < most && len(picked) < relay.MaxRegions && from(c) && usable(c.Region) {
				picked = append(picked, c.Region.Region)
				taken++
			}
		}
		return taken
	}
	near := take(ownRegions, func(c candidate) bool { return l.Country != "" && c.Country == l.Country && c.Penalty == 0 })
	take(ownRegions-near, func(candidate) bool { return true })
	if l.Country != "" {
		far := func(c candidate) bool { return c.Country != "" && c.Country != l.Country }
		idle := take(abroad, func(c candidate) bool { return far(c) && c.Penalty == 0 })
		take(abroad-idle, far)
	}
	for i := range preferred {
		if len(picked) < relay.MaxRegions && usable(&preferred[i]) {
			picked = append(picked, preferred[i].Region)
		}
	}
	if group != relay.Official {
		return picked
	}
	// A browser takes no pin, so one of the regions has to do without.
	named := func(r relay.Region) bool { return r.Pin == "" && relay.Trusted(r.URL, main) }
	if slices.ContainsFunc(picked, named) {
		return picked
	}
	var found *Region
	for _, c := range own {
		if found == nil && named(c.Region.Region) && usable(c.Region) {
			found = c.Region
		}
	}
	for i := range preferred {
		if found == nil && named(preferred[i].Region) && usable(&preferred[i]) {
			found = &preferred[i]
		}
	}
	switch {
	case found == nil:
	case len(picked) < relay.MaxRegions:
		picked = append(picked, found.Region)
	default:
		picked[len(picked)-1] = found.Region // All have a pin.
	}
	return picked
}

// leg is a region this host is signed in to, for the devices.
type leg struct {
	region relay.Region
	rtt    *int64
}

func (l leg) written() string {
	if l.rtt == nil {
		return "null"
	}
	return strconv.FormatInt(*l.rtt, 10)
}

// fewer leaves no more legs than a device reads: the main relay, and the fastest of both groups in turn.
func fewer(legs []leg, main string, groupOf func(relay.Region) relay.Group) []leg {
	if len(legs) <= relay.MaxRegions {
		return legs
	}
	type ranked struct {
		leg
		order int
	}
	var mains, official, community []ranked
	for i, l := range legs {
		switch {
		case l.region.URL == main || l.region.ID == "main":
			mains = append(mains, ranked{l, i})
		case groupOf(l.region) == relay.Official:
			official = append(official, ranked{l, i})
		default:
			community = append(community, ranked{l, i})
		}
	}
	faster := func(a, b ranked) int {
		if (a.rtt == nil) != (b.rtt == nil) {
			if a.rtt != nil {
				return -1
			}
			return 1
		}
		if a.rtt != nil && *a.rtt != *b.rtt {
			return cmp.Compare(*a.rtt, *b.rtt)
		}
		return cmp.Compare(a.order, b.order)
	}
	slices.SortFunc(official, faster)
	slices.SortFunc(community, faster)
	kept := head(mains, 1)
	for i := 0; i < max(len(official), len(community)); i++ {
		for _, group := range [][]ranked{official, community} {
			if i < len(group) && len(kept) < relay.MaxRegions {
				kept = append(kept, group[i])
			}
		}
	}
	slices.SortFunc(kept, func(a, b ranked) int { return cmp.Compare(a.order, b.order) })
	legs = make([]leg, len(kept))
	for i, k := range kept {
		legs[i] = k.leg
	}
	return legs
}
