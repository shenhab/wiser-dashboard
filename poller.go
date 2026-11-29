package main

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The poller keeps the cache filled from the hub, gently: a hub that is asked
// too much locks everyone out. Everything in /data/domain/ comes from one
// read of it; each read waits its turn on a timetable.

// wholeDomain names the single read of /data/domain/ in the timetable.
const wholeDomain = "/data/domain/"

// domainEvery is how often the domain (rooms, temperatures, relays, hot water,
// devices, system) is read.
const domainEvery = 15 * time.Second

// What the hub keeps outside the domain changes seldom, so each is read on its
// own timetable, one at a time: outsideGap apart, or firstGap while some have
// never been read (after a start). A hub without one is asked again a day on.
var (
	outsideEvery = map[string]time.Duration{
		"schedules": 30 * time.Minute, "network": 15 * time.Minute, "status": 15 * time.Minute,
		"opentherm": time.Hour, // the first generation's spelling
	}
	// Only second-generation hubs have these.
	outsideEveryV2 = map[string]time.Duration{
		"openTherm": time.Hour, "weather": 30 * time.Minute, "weatherForecast": 30 * time.Minute,
		"matter": time.Hour, "matterFabrics": time.Hour, "services": time.Hour,
		"seasonalComfort": time.Hour, "featureflags": time.Hour,
	}
)

// outsideOrder is who goes first when several are due: what the page shows
// most, first.
var outsideOrder = []string{"schedules", "network", "status", "opentherm", "openTherm", "weather", "weatherForecast",
	"seasonalComfort", "matter", "matterFabrics", "services", "featureflags"}

// A hub that cuts the whole read off part-way (as a faulty first-generation
// one did) is read a collection at a time instead, and asked for the whole
// read again a day later, in case its firmware has been mended.
const (
	sectionEvery = 15 * time.Second // rooms, channels, hot water, room thermostats
	mediumEvery  = time.Minute      // devices, system
	rareEvery    = 5 * time.Minute  // the rest of the domain
	retryWhole   = 24 * time.Hour
)

const (
	outsideGap   = 30 * time.Second
	firstGap     = 5 * time.Second
	missingEvery = 24 * time.Hour
)

type Poller struct {
	hub   *Hub
	store *Store
	kick  chan string
	tick  time.Duration // how often it looks for something due

	due       map[string]time.Time // when each read is next due
	inDomain  map[string]bool      // the collections the last domain read had
	outsideAt time.Time            // no read outside the domain before this
}

func NewPoller(h *Hub, s *Store) *Poller {
	return &Poller{hub: h, store: s, kick: make(chan string, 32), tick: time.Second, due: map[string]time.Time{}}
}

// Refresh asks for a section to be read next (empty = the whole domain).
func (p *Poller) Refresh(section string) {
	select {
	case p.kick <- section:
	default:
	}
}

func (p *Poller) Run(ctx context.Context) {
	gen := p.hub.gen.Load()
	for ctx.Err() == nil {
		if g := p.hub.gen.Load(); g != gen {
			// Another hub or secret: start again from nothing.
			gen = g
			p.store.Clear()
			p.due = map[string]time.Time{}
			p.inDomain = nil
			p.outsideAt = time.Time{}
		}
		if !p.hub.Ready() {
			p.wait(ctx, 2*time.Second)
			continue
		}
		if p.hub.Paused() != nil {
			// Nothing would reach the hub: keep every read's turn for after.
			p.wait(ctx, p.tick)
			continue
		}
		p.drainKicks(ctx)
		if name := p.next(p.hub.now()); name != "" {
			p.read(ctx, name)
			continue
		}
		p.wait(ctx, p.tick)
	}
}

// outside is this hub's timetable outside the domain.
func (p *Poller) outside() map[string]time.Duration {
	if hubGeneration(p.store) < 2 {
		return outsideEvery
	}
	all := maps.Clone(outsideEvery)
	maps.Copy(all, outsideEveryV2)
	return all
}

// sectionByOne says whether the domain is read a collection at a time: the
// hub cut the whole read off less than a day ago.
func (p *Poller) sectionByOne(now time.Time) bool {
	at := p.store.CutOff()
	return !at.IsZero() && now.Before(at.Add(retryWhole))
}

// inTurn is everything read one at a time, outsideGap apart, with how often:
// what's outside the domain and, read a collection at a time, the domain's
// rarer collections.
func (p *Poller) inTurn(byOne bool) ([]string, map[string]time.Duration) {
	every := p.outside()
	order := []string{}
	for _, name := range outsideOrder {
		if _, ok := every[name]; ok {
			order = append(order, name)
		}
	}
	if !byOne {
		return order, every
	}
	every = maps.Clone(every)
	rare := []string{"Schedule", "Zigbee", "Cloud", "SmartValve", "SmartPlug"}
	rare = append(rare, extraCandidates...)
	if hubGeneration(p.store) >= 2 {
		for _, name := range v2Candidates {
			if strings.HasPrefix(sectionPath(name), "/data/domain/") {
				rare = append(rare, name)
			}
		}
	}
	for _, name := range rare {
		every[name] = rareEvery
	}
	return append(order, rare...), every
}

// next is the read that is due now, if any: the domain first (whole, or its
// busy collections one by one), then the most overdue of the rest, if it is
// their turn.
func (p *Poller) next(now time.Time) string {
	byOne := p.sectionByOne(now)
	if !byOne {
		if !now.Before(p.due[wholeDomain]) {
			return wholeDomain
		}
	} else {
		for _, name := range append(append([]string(nil), fastSections...), mediumSections...) {
			if !now.Before(p.due[name]) {
				return name
			}
		}
	}
	if now.Before(p.outsideAt) {
		return ""
	}
	order, _ := p.inTurn(byOne)
	best := ""
	for _, name := range order {
		if due := p.due[name]; !now.Before(due) && (best == "" || due.Before(p.due[best])) {
			best = name
		}
	}
	return best
}

func (p *Poller) read(ctx context.Context, name string) {
	now := p.hub.now()
	if name == wholeDomain {
		p.due[name] = now.Add(domainEvery)
		p.readDomain(ctx)
		return
	}
	status := p.fetch(ctx, name)
	if slices.Contains(fastSections, name) {
		p.due[name] = now.Add(sectionEvery)
		return
	}
	if slices.Contains(mediumSections, name) {
		p.due[name] = now.Add(mediumEvery)
		return
	}
	order, everyOf := p.inTurn(p.sectionByOne(now))
	every := everyOf[name]
	if status == 404 && !p.store.has(name) {
		every = missingEvery // this hub hasn't got it: not again soon
	}
	p.due[name] = now.Add(every)
	p.outsideAt = now.Add(outsideGap)
	for _, n := range order {
		if _, seen := p.due[n]; !seen {
			p.outsideAt = now.Add(firstGap) // some never read yet: fill in sooner
			break
		}
	}
}

// readDomain reads /data/domain/ and keeps each collection in it.
func (p *Poller) readDomain(ctx context.Context) {
	r := p.hub.Do(ctx, "GET", wholeDomain, nil, false)
	if r.Status == 200 && (r.Err != nil || !json.Valid(r.Body)) {
		// The hub answered but cut it off: read it a collection at a time.
		p.store.setCutOff(p.hub.now())
		log.Printf("the hub cut the whole read of %s off after %d bytes: reading it a collection at a time", wholeDomain, len(r.Body))
		return
	}
	if r.Status == 404 {
		// The hub hasn't got the whole read at all: the same, a collection at a time.
		p.store.setCutOff(p.hub.now())
		log.Printf("the hub has no whole read of %s: reading it a collection at a time", wholeDomain)
		return
	}
	if r.Err != nil || r.Status != 200 {
		return
	}
	var domain map[string]json.RawMessage
	if json.Unmarshal(r.Body, &domain) != nil {
		return
	}
	p.store.setCutOff(time.Time{}) // whole again: no more one by one
	for name, data := range domain {
		p.store.set(name, data, r.Dur)
	}
	for name := range p.inDomain {
		if _, ok := domain[name]; !ok {
			p.store.drop(name) // gone from the hub (the last device of a kind removed)
		}
	}
	p.inDomain = map[string]bool{}
	for name := range domain {
		p.inDomain[name] = true
	}
}

func (p *Poller) wait(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case s := <-p.kick:
		p.handleKick(ctx, s)
	case <-time.After(d):
	}
}

func (p *Poller) drainKicks(ctx context.Context) {
	for {
		select {
		case s := <-p.kick:
			p.handleKick(ctx, s)
		default:
			return
		}
	}
}

// handleKick reads a section now, after a change: one section on its own,
// or the whole domain.
func (p *Poller) handleKick(ctx context.Context, section string) {
	if section == "" {
		p.read(ctx, wholeDomain)
		return
	}
	p.fetch(ctx, section)
}

// fetch reads one section on its own, and says the hub's status (0: none).
func (p *Poller) fetch(ctx context.Context, name string) int {
	r := p.hub.Do(ctx, "GET", sectionPath(name), nil, false)
	switch {
	case r.Err != nil:
		p.store.setError(name, r.Err.Error())
	case r.Status == 404 && !p.store.has(name):
		// This hub has no such section: nothing to show, and nothing wrong.
	case r.Status != 200:
		p.store.setError(name, "HTTP "+strconv.Itoa(r.Status)+": "+strings.TrimSpace(string(r.Body)))
	case !json.Valid(r.Body):
		p.store.setError(name, "incomplete response from hub")
	default:
		p.store.set(name, r.Body, r.Dur)
	}
	return r.Status
}
