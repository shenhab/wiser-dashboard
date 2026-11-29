package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// Spacing requests out is tested on its own; elsewhere it only slows tests down.
	hubMinGap = time.Millisecond
	os.Exit(m.Run())
}

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// guardedHub is a hub client on a fake clock, pointed at a mock hub.
func guardedHub(t *testing.T, h *generationHub, secret string) (*Hub, *fakeClock) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	clock := newFakeClock()
	hub := NewHub()
	hub.now = clock.Now
	hub.SetTarget(hostPort(srv.URL), secret)
	return hub, clock
}

// dataAsked is what the hub was asked for under /data/: the client's own check
// of how the hub is reached (GET /, on first contact) isn't counted.
func dataAsked(h *generationHub) []string {
	var out []string
	for _, r := range h.asked() {
		if strings.HasPrefix(r, "GET /data/") || strings.HasPrefix(r, "PATCH /data/") {
			out = append(out, r)
		}
	}
	return out
}

func get(hub *Hub, path string) result {
	return hub.Do(context.Background(), "GET", path, nil, false)
}

// TestRefusedSecretPausesEveryRequest: once the hub refuses the secret, nothing
// reaches it until the pause is over; then a single try goes through.
func TestRefusedSecretPausesEveryRequest(t *testing.T) {
	h := secondGeneration()
	hub, clock := guardedHub(t, h, "stale-secret")

	if r := get(hub, "/data/domain/System"); r.Status != 401 {
		t.Fatalf("first request: status %d, err %v; want the hub's 401", r.Status, r.Err)
	}
	for i := 0; i < 5; i++ {
		r := get(hub, "/data/domain/Room")
		var paused *PausedError
		if !errors.As(r.Err, &paused) {
			t.Fatalf("request while paused: status %d, err %v; want a PausedError", r.Status, r.Err)
		}
	}
	if n := len(dataAsked(h)); n != 1 {
		t.Fatalf("the hub was asked %d times while paused, want only the first: %v", n, dataAsked(h))
	}

	clock.Advance(59 * time.Second)
	get(hub, "/data/domain/Room")
	if n := len(dataAsked(h)); n != 1 {
		t.Errorf("asked again %v after the refusal, before the minute was up", 59*time.Second)
	}
	clock.Advance(2 * time.Second)
	if r := get(hub, "/data/domain/Room"); r.Status != 401 {
		t.Errorf("after a minute: status %d, err %v; want one more try at the hub", r.Status, r.Err)
	}
	if n := len(dataAsked(h)); n != 2 {
		t.Errorf("the hub was asked %d times, want 2", n)
	}
}

// TestNewSecretEndsThePause: saving a secret tries it at once, whatever the
// pause the old one had earned.
func TestNewSecretEndsThePause(t *testing.T) {
	h := secondGeneration()
	hub, _ := guardedHub(t, h, "stale-secret")
	get(hub, "/data/domain/System")
	ip, _ := hub.Target()

	hub.SetTarget(ip, "hub-secret")
	if r := get(hub, "/data/domain/System"); r.Status != 200 {
		t.Fatalf("with the new secret: status %d, err %v; want the hub's answer at once", r.Status, r.Err)
	}
}

// lockedHub refuses every secret while locked, as a hub does during a lockout.
type lockedHub struct {
	mu     sync.Mutex
	locked bool
	asked  int
}

func (h *lockedHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/data/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	h.mu.Lock()
	h.asked++
	locked := h.locked
	h.mu.Unlock()
	if locked {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"Error":"Unauthorized"}`))
		return
	}
	w.Write([]byte(`{}`))
}

func (h *lockedHub) set(locked bool) {
	h.mu.Lock()
	h.locked = locked
	h.mu.Unlock()
}

func (h *lockedHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.asked
}

// TestRefusalPausesGrow: tried every 10 s, a refusing hub is asked at 0, 1, 3,
// 8, 18 minutes and then every 15; once it answers, the pauses start over.
func TestRefusalPausesGrow(t *testing.T) {
	h := &lockedHub{locked: true}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	clock := newFakeClock()
	hub := NewHub()
	hub.now = clock.Now
	hub.SetTarget(hostPort(srv.URL), "hub-secret")
	start := clock.Now()

	var at []int // minutes since the start at which the hub was asked
	poll := func(d time.Duration) {
		for end := clock.Now().Add(d); clock.Now().Before(end); clock.Advance(10 * time.Second) {
			before := h.count()
			get(hub, "/data/domain/Room")
			if h.count() > before {
				at = append(at, int(clock.Now().Sub(start)/time.Minute))
			}
		}
	}
	poll(2 * time.Hour)
	want := []int{0, 1, 3, 8, 18, 33, 48, 63, 78, 93, 108}
	if !slices.Equal(at, want) {
		t.Fatalf("asked at minutes %v, want %v", at, want)
	}

	// The lockout ends: the next try gets through, and the pauses start over.
	h.set(false)
	clock.Advance(15 * time.Minute)
	if r := get(hub, "/data/domain/Room"); r.Status != 200 {
		t.Fatalf("after the lockout: status %d, err %v", r.Status, r.Err)
	}
	h.set(true)
	get(hub, "/data/domain/Room")
	clock.Advance(61 * time.Second)
	before := h.count()
	get(hub, "/data/domain/Room")
	if h.count() == before {
		t.Error("a new refusal after an answer should pause one minute, not fifteen")
	}
}

// TestSilentHubPausesGrow: a hub that doesn't answer is tried at 0, 5, 20, 50
// seconds, then 1, 2 and every 5 minutes, and the pause says why.
func TestSilentHubPausesGrow(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := hostPort(srv.URL)
	srv.Close() // nothing listens there any more
	clock := newFakeClock()
	hub := NewHub()
	hub.now = clock.Now
	hub.SetTarget(addr, "hub-secret")
	start := clock.Now()

	var at []int // seconds since the start at which the hub was tried
	var paused *PausedError
	for clock.Now().Before(start.Add(15 * time.Minute)) {
		r := get(hub, "/data/domain/Room")
		if !errors.As(r.Err, &paused) {
			at = append(at, int(clock.Now().Sub(start)/time.Second))
		}
		clock.Advance(time.Second)
	}
	want := []int{0, 5, 20, 50, 110, 230, 530, 830}
	if !slices.Equal(at, want) {
		t.Fatalf("tried at seconds %v, want %v", at, want)
	}
	if !strings.Contains(paused.Error(), "isn't answering") {
		t.Errorf("pause message %q should say the hub isn't answering", paused.Error())
	}
}

// TestCommandWhilePausedIsAnsweredAtOnce: Home Assistant or the Matter bridge
// changing something while the hub refuses the secret gets 503 with when to
// try again, and the hub isn't asked.
func TestCommandWhilePausedIsAnsweredAtOnce(t *testing.T) {
	h := secondGeneration()
	hub, clock := guardedHub(t, h, "stale-secret")
	get(hub, "/data/domain/System") // refused: the pause starts
	asked := len(dataAsked(h))

	store := NewStore()
	ts := httptest.NewServer((&Server{hub: hub, store: store, poller: NewPoller(hub, store), history: NewHistory(""), health: NewHealth(""), listen: "127.0.0.1:0"}).routes())
	t.Cleanup(ts.Close)
	req, _ := http.NewRequest("PATCH", ts.URL+"/data/domain/Room/1", strings.NewReader(`{"RequestOverride":{"Type":"Manual","SetPoint":210}}`))
	req.Header.Set("SECRET", "stale-secret")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)

	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", res.StatusCode)
	}
	wait := clock.Now().Add(time.Minute).Sub(clock.Now())
	if got := res.Header.Get("Retry-After"); got != strconv.Itoa(int(wait.Seconds())) {
		t.Errorf("Retry-After %q, want %v in seconds", got, wait)
	}
	if !strings.Contains(string(body), "refused the secret") {
		t.Errorf("body %s should say the hub refused the secret", body)
	}
	if n := len(dataAsked(h)); n != asked {
		t.Errorf("the hub was asked during the pause: %v", dataAsked(h)[asked:])
	}
}

// timedHub notes when each request arrives.
type timedHub struct {
	mu sync.Mutex
	at []time.Time
}

func (h *timedHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/data/") {
		h.mu.Lock()
		h.at = append(h.at, time.Now())
		h.mu.Unlock()
	}
	w.Write([]byte(`{}`))
}

// TestRequestsAreSpacedOut: however many parts of the dashboard want the hub
// at once, requests reach it at least 250 ms apart.
func TestRequestsAreSpacedOut(t *testing.T) {
	h := &timedHub{}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	hub := NewHub()
	hub.minGap = requestGap // other tests run with a shorter one
	hub.SetTarget(hostPort(srv.URL), "hub-secret")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(high bool) {
			defer wg.Done()
			hub.Do(context.Background(), "GET", "/data/domain/Room", nil, high)
		}(i%2 == 0)
	}
	wg.Wait()
	if len(h.at) != 6 {
		t.Fatalf("%d requests arrived, want 6", len(h.at))
	}
	for i := 1; i < len(h.at); i++ {
		if gap := h.at[i].Sub(h.at[i-1]); gap < 240*time.Millisecond {
			t.Errorf("requests %d and %d arrived %v apart, want at least 250ms", i, i+1, gap.Round(time.Millisecond))
		}
	}
}

// TestBackgroundReadsKeepToABudget: however much background reading is asked
// for, no more than the budget reaches the hub in a window; a command isn't
// held back by it.
func TestBackgroundReadsKeepToABudget(t *testing.T) {
	h := &timedHub{}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	hub := NewHub()
	hub.budget, hub.window = 3, 400*time.Millisecond
	hub.SetTarget(hostPort(srv.URL), "hub-secret")

	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); get(hub, "/data/domain/Room") }()
	}
	time.Sleep(50 * time.Millisecond) // the budget is spent; three reads wait
	commanded := time.Now()
	hub.Do(context.Background(), "PATCH", "/data/domain/Room/1", []byte(`{}`), true)
	if took := time.Since(commanded); took > 150*time.Millisecond {
		t.Errorf("a command waited %v behind the budget", took.Round(time.Millisecond))
	}
	wg.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()
	early := 0
	for _, at := range h.at {
		if at.Sub(start) < 400*time.Millisecond {
			early++
		}
	}
	if early != 4 { // three reads and the command
		t.Errorf("%d requests reached the hub in the first window, want the budget of 3 plus the command", early)
	}
}

// TestStateSaysTheHubIsPaused: the page learns that the hub refused the secret
// and when it will be tried again, to say so.
func TestStateSaysTheHubIsPaused(t *testing.T) {
	h := secondGeneration()
	hub, clock := guardedHub(t, h, "stale-secret")
	store := NewStore()
	srv := &Server{hub: hub, store: store, poller: NewPoller(hub, store), history: NewHistory(""), health: NewHealth(""), listen: "127.0.0.1:0"}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	state := func() map[string]any {
		t.Helper()
		res, err := http.Get(ts.URL + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		json.NewDecoder(res.Body).Decode(&m)
		return m
	}
	if p := state()["hubPause"]; p != nil {
		t.Errorf("before any refusal: hubPause %v", p)
	}
	get(hub, "/data/domain/System")
	p, _ := state()["hubPause"].(map[string]any)
	if p == nil || p["refused"] != true || p["until"] != clock.Now().Add(time.Minute).Format(time.RFC3339) {
		t.Errorf("after a refusal: hubPause %v, want refused until %s", p, clock.Now().Add(time.Minute).Format(time.RFC3339))
	}
}

// TestPausesAreLoggedOnce: the log says when and why requests pause, and when
// the hub answers again, once each, not for every request turned away.
func TestPausesAreLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	h := &lockedHub{locked: true}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	clock := newFakeClock()
	hub := NewHub()
	hub.now = clock.Now
	hub.SetTarget(hostPort(srv.URL), "hub-secret")

	for i := 0; i < 3; i++ {
		get(hub, "/data/domain/Room")
		clock.Advance(10 * time.Second)
	}
	clock.Advance(time.Minute)
	get(hub, "/data/domain/Room") // refused again: the pause grows, still one trouble
	h.set(false)
	clock.Advance(2 * time.Minute)
	get(hub, "/data/domain/Room")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var refused, again int
	for _, l := range lines {
		if strings.Contains(l, "refused the secret") {
			refused++
		}
		if strings.Contains(l, "answering again") {
			again++
		}
	}
	if refused != 1 || again != 1 {
		t.Errorf("logged %d refusal and %d recovery lines, want one each:\n%s", refused, again, buf.String())
	}
}
