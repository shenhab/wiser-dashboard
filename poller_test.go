package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// domainHub serves a whole domain at /data/domain/ and each collection on its
// own, like a real hub. It can cut the whole read off part-way, as a faulty
// first-generation hub did.
type domainHub struct {
	mu        sync.Mutex
	domain    map[string]json.RawMessage
	outside   map[string]string // paths outside the domain, e.g. /data/schedules/
	cutOff    bool              // cut /data/domain/ off part-way
	requested []string
	clock     *fakeClock // when set, the time of each request is noted
	at        map[string][]time.Time
}

func newDomainHub() *domainHub {
	return &domainHub{
		domain: map[string]json.RawMessage{
			"System":   json.RawMessage(`{"ActiveSystemVersion":"4.52.3","HardwareGeneration":2}`),
			"Room":     json.RawMessage(`[{"id":1,"Name":"Lounge","CalculatedTemperature":195}]`),
			"HotWater": json.RawMessage(`[{"id":2,"WaterHeatingState":"Off"}]`),
			"RoomStat": json.RawMessage(`[{"id":3,"MeasuredHumidity":59}]`),
		},
		outside: map[string]string{"/data/schedules/": `{"Heating":[]}`, "/data/network/": `{}`},
	}
}

func (h *domainHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/data/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.mu.Lock()
	h.requested = append(h.requested, r.Method+" "+r.URL.Path)
	if h.clock != nil {
		if h.at == nil {
			h.at = map[string][]time.Time{}
		}
		h.at[r.URL.Path] = append(h.at[r.URL.Path], h.clock.Now())
	}
	whole, _ := json.Marshal(h.domain)
	one, inDomain := h.domain[strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/data/domain/")]
	out, isOutside := h.outside[r.URL.Path]
	cutOff := h.cutOff
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Header.Get("SECRET") != "hub-secret":
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/data/domain/" && cutOff:
		// Promise the whole reply, send part of it, and hang up.
		w.Header().Set("Content-Length", "100000")
		w.WriteHeader(200)
		w.Write(whole[:len(whole)/2])
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	case r.URL.Path == "/data/domain/":
		w.Write(whole)
	case inDomain:
		w.Write(one)
	case isOutside:
		w.Write([]byte(out))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (h *domainHub) asked(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.requested {
		if r == "GET "+path {
			n++
		}
	}
	return n
}

func (h *domainHub) set(f func(h *domainHub)) {
	h.mu.Lock()
	f(h)
	h.mu.Unlock()
}

// polling runs a poller on a fake clock against h until the test ends.
func polling(t *testing.T, h http.Handler) (*Poller, *Store, *fakeClock) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	clock := newFakeClock()
	hub := NewHub()
	hub.now = clock.Now
	if d, ok := h.(*domainHub); ok {
		d.set(func(d *domainHub) { d.clock = clock })
	}
	hub.SetTarget(hostPort(srv.URL), "hub-secret")
	store := NewStore()
	p := NewPoller(hub, store)
	p.tick = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return p, store, clock
}

func sectionData(store *Store, name string) string {
	return string(store.Snapshot()[name].Data)
}

// TestOneRequestReadsTheWholeDomain: every collection comes from a single read
// of /data/domain/, none from a request of its own.
func TestOneRequestReadsTheWholeDomain(t *testing.T) {
	h := newDomainHub()
	_, store, _ := polling(t, h)

	until(t, func() bool {
		return store.has("Room") && store.has("System") && store.has("HotWater") && store.has("RoomStat")
	})
	if got := sectionData(store, "Room"); got != string(h.domain["Room"]) {
		t.Errorf("Room is %s, want the domain's %s", got, h.domain["Room"])
	}
	if n := h.asked("/data/domain/"); n != 1 {
		t.Errorf("/data/domain/ was read %d times, want once", n)
	}
	for name := range h.domain {
		if n := h.asked("/data/domain/" + name); n != 0 {
			t.Errorf("%s was read on its own %d times", name, n)
		}
	}
}

// settled waits a little for the poller to act on the fake clock's new time.
func settled() { time.Sleep(60 * time.Millisecond) }

// TestDomainIsReadEvery15Seconds: not more often, and not less.
func TestDomainIsReadEvery15Seconds(t *testing.T) {
	h := newDomainHub()
	_, store, clock := polling(t, h)
	until(t, func() bool { return store.has("Room") })

	clock.Advance(14 * time.Second)
	settled()
	if n := h.asked("/data/domain/"); n != 1 {
		t.Fatalf("read %d times within 15 s, want once", n)
	}
	h.set(func(h *domainHub) {
		h.domain["Room"] = json.RawMessage(`[{"id":1,"Name":"Lounge","CalculatedTemperature":201}]`)
	})
	clock.Advance(time.Second)
	until(t, func() bool { return strings.Contains(sectionData(store, "Room"), "201") })
	if n := h.asked("/data/domain/"); n != 2 {
		t.Errorf("read %d times after 15 s, want twice", n)
	}
}

// TestCollectionGoneFromTheDomainIsDropped: what the hub no longer lists isn't
// kept as it was.
func TestCollectionGoneFromTheDomainIsDropped(t *testing.T) {
	h := newDomainHub()
	_, store, clock := polling(t, h)
	until(t, func() bool { return store.has("HotWater") })

	h.set(func(h *domainHub) { delete(h.domain, "HotWater") })
	clock.Advance(domainEvery)
	until(t, func() bool { return !store.has("HotWater") })
	if !store.has("Room") {
		t.Error("Room went too")
	}
}

// TestOutsideTheDomainIsReadInTurn: schedules every 30 minutes, the network
// every 15, one read at a time and never two together.
func TestOutsideTheDomainIsReadInTurn(t *testing.T) {
	h := newDomainHub()
	_, store, clock := polling(t, h)
	until(t, func() bool { return store.has("schedules") })
	start := clock.Now()
	for clock.Now().Sub(start) < 59*time.Minute {
		clock.Advance(30 * time.Second)
		time.Sleep(15 * time.Millisecond)
	}
	settled()

	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.at["/data/schedules/"]); n != 2 {
		t.Errorf("schedules read %d times in an hour, want 2 (every 30 min)", n)
	}
	if n := len(h.at["/data/network/"]); n != 4 {
		t.Errorf("network read %d times in an hour, want 4 (every 15 min)", n)
	}
	seen := map[time.Time]string{}
	for path, times := range h.at {
		if path == "/data/domain/" {
			continue
		}
		for _, at := range times {
			if other, ok := seen[at]; ok {
				t.Errorf("%s and %s were read together at %s", other, path, at.Format("15:04:05"))
			}
			seen[at] = path
		}
	}
}

// TestCutOffHubIsReadSectionBySection: a hub that cuts the whole read off is
// asked for it once, then read a collection at a time, rooms every 15 s.
func TestCutOffHubIsReadSectionBySection(t *testing.T) {
	h := newDomainHub()
	h.cutOff = true
	_, store, clock := polling(t, h)
	until(t, func() bool { return store.has("Room") && store.has("System") })

	for i := 0; i < 8; i++ { // two minutes
		clock.Advance(domainEvery)
		settled()
	}
	if n := h.asked("/data/domain/"); n != 1 {
		t.Errorf("the whole read was tried %d times, want once", n)
	}
	if n := h.asked("/data/domain/Room"); n < 8 {
		t.Errorf("rooms read %d times in two minutes, want every 15 s", n)
	}
}

// TestCutOffIsRememberedAndRetriedADayOn: after a restart the dashboard
// doesn't try the whole read again at once; a day after the cut-off it does,
// and once the hub serves it whole, that's how it's read again.
func TestCutOffIsRememberedAndRetriedADayOn(t *testing.T) {
	h := newDomainHub()
	h.cutOff = true
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	saved := t.TempDir() + "/hub-data.json"
	clock := newFakeClock()
	h.clock = clock

	run := func() (*Store, func()) {
		hub := NewHub()
		hub.now = clock.Now
		hub.SetTarget(hostPort(srv.URL), "hub-secret")
		store := NewStore()
		store.Load(saved, hostPort(srv.URL))
		p := NewPoller(hub, store)
		p.tick = 5 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); p.Run(ctx) }()
		return store, func() { cancel(); <-done; store.Save(saved, hostPort(srv.URL)) }
	}

	store, stop := run()
	until(t, func() bool { return store.has("Room") })
	stop()

	store, stop = run() // a restart
	t.Cleanup(stop)
	until(t, func() bool { return h.asked("/data/domain/Room") >= 2 })
	if n := h.asked("/data/domain/"); n != 1 {
		t.Fatalf("after a restart the whole read was tried again (%d tries)", n)
	}

	h.set(func(h *domainHub) { h.cutOff = false }) // mended
	clock.Advance(retryWhole)
	until(t, func() bool { return h.asked("/data/domain/") == 2 })
	rooms := h.asked("/data/domain/Room")
	for i := 0; i < 4; i++ {
		clock.Advance(domainEvery)
		settled()
	}
	if n := h.asked("/data/domain/"); n < 5 {
		t.Errorf("the whole read was used %d times after the mend, want every 15 s", n)
	}
	if n := h.asked("/data/domain/Room"); n != rooms {
		t.Errorf("rooms still read on their own %d times after the whole read worked", n-rooms)
	}
}

// TestRefusedOrSilentWholeReadIsNoCutOff: a lockout or a hub that's away isn't
// mistaken for one that cuts the whole read off.
func TestRefusedOrSilentWholeReadIsNoCutOff(t *testing.T) {
	for _, c := range []struct {
		name    string
		handler http.Handler
	}{
		{"refused", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })},
		{"server error", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) })},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, store, _ := polling(t, c.handler)
			until(t, func() bool {
				var paused *PausedError
				return errors.As(p.hub.guard.check(p.hub.now()), &paused)
			})
			settled()
			if at := store.CutOff(); !at.IsZero() {
				t.Errorf("taken for a hub that cuts the whole read off (at %s)", at)
			}
		})
	}
}

// advanceUntil moves the fake clock step by step until cond holds.
func advanceUntil(t *testing.T, clock *fakeClock, step time.Duration, cond func() bool) {
	t.Helper()
	for i := 0; !cond(); i++ {
		if i == 500 {
			t.Fatal("timed out moving the clock")
		}
		clock.Advance(step)
		time.Sleep(5 * time.Millisecond)
	}
}

// TestForwardedReadIsNotReadAgain: Home Assistant reading one room through the
// dashboard costs the hub that one request, not a second read of all rooms.
func TestForwardedReadIsNotReadAgain(t *testing.T) {
	h := newDomainHub()
	p, store, _ := polling(t, h)
	until(t, func() bool { return store.has("Room") })
	ts := httptest.NewServer((&Server{hub: p.hub, store: store, poller: p, history: NewHistory(""), health: NewHealth(""), listen: "127.0.0.1:0"}).routes())
	t.Cleanup(ts.Close)
	h.set(func(h *domainHub) { h.domain["Room/1"] = json.RawMessage(`{"id":1,"Name":"Lounge"}`) })

	req, _ := http.NewRequest("GET", ts.URL+"/data/domain/Room/1", nil)
	req.Header.Set("SECRET", "hub-secret")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || h.asked("/data/domain/Room/1") != 1 {
		t.Fatalf("status %d, hub asked %d times for the room", res.StatusCode, h.asked("/data/domain/Room/1"))
	}
	settled()
	if n := h.asked("/data/domain/Room"); n != 0 {
		t.Errorf("all rooms were read again %d times after a read of one", n)
	}
}

// TestEverythingOutsideTheDomainHasItsTurn: a path on the timetable but not in
// the order of turns would never be read.
func TestEverythingOutsideTheDomainHasItsTurn(t *testing.T) {
	for _, every := range []map[string]time.Duration{outsideEvery, outsideEveryV2} {
		for name := range every {
			if !slices.Contains(outsideOrder, name) {
				t.Errorf("%s is on the timetable but never has its turn", name)
			}
		}
	}
}

// TestHubWithoutTheWholeReadIsReadSectionBySection: a hub that hasn't got
// /data/domain/ at all (404) is read a collection at a time, like one that cuts
// it off.
func TestHubWithoutTheWholeReadIsReadSectionBySection(t *testing.T) {
	h := newDomainHub()
	partOnly := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/data/domain/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h.ServeHTTP(w, r)
	})
	_, store, _ := polling(t, partOnly)
	until(t, func() bool { return store.has("Room") && store.has("System") })
	if at := store.CutOff(); at.IsZero() {
		t.Error("not remembered as a hub without the whole read")
	}
}

// TestReadMeetingAPauseKeepsItsTurn: a hub that fails once leaves nothing
// unread for a day; only a hub that says it hasn't got something (404) does.
func TestReadMeetingAPauseKeepsItsTurn(t *testing.T) {
	h := newDomainHub()
	var once sync.Once
	flaky := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failed := false
		if r.URL.Path == "/data/domain/" {
			once.Do(func() { failed = true })
		}
		if failed {
			w.WriteHeader(http.StatusServiceUnavailable) // the guard pauses for 5 s
			return
		}
		h.ServeHTTP(w, r)
	})
	_, store, clock := polling(t, flaky)
	advanceUntil(t, clock, time.Second, func() bool { return store.has("schedules") && store.has("network") })
}

// TestNoCutOffIsSavedAsNothing: a hub that serves the whole read leaves no
// cut-off in the saved data.
func TestNoCutOffIsSavedAsNothing(t *testing.T) {
	store := NewStore()
	store.set("Room", []byte(`[]`), 0)
	path := t.TempDir() + "/hub-data.json"
	if err := store.Save(path, "192.168.1.5"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "wholeDomainCutOff") {
		t.Errorf("saved %s", b)
	}
}
