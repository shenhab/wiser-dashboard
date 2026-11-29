package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// generationHub stands in for a hub of a hardware generation. It answers every
// section with an empty value, except System, and 404 for the paths a
// generation doesn't have; it notes each path it is asked for.
type generationHub struct {
	mu        sync.Mutex
	system    string
	missing   map[string]bool
	requested []string
}

func (h *generationHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requested = append(h.requested, r.Method+" "+r.URL.Path)
	missing := h.missing[r.URL.Path]
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Header.Get("SECRET") != "hub-secret":
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"Error":"Unauthorized"}`))
	case r.URL.Path == "/data/domain/System":
		w.Write([]byte(h.system))
	case missing:
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"Error":"Not Found","StatusCode":404}`))
	case strings.HasPrefix(r.URL.Path, "/data/"):
		if strings.Contains(r.URL.Path, "domain/") {
			w.Write([]byte(`[]`))
		} else {
			w.Write([]byte(`{}`))
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (h *generationHub) asked(...string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.requested...)
}

func (h *generationHub) wasAsked(path string) bool {
	for _, r := range h.asked() {
		if r == "GET "+path {
			return true
		}
	}
	return false
}

// firstGeneration lacks the second generation's paths, as the real one does.
func firstGeneration() *generationHub {
	missing := map[string]bool{}
	for _, n := range v2Candidates {
		missing[sectionPath(n)] = true
	}
	return &generationHub{system: `{"ActiveSystemVersion":"3.18.3"}`, missing: missing}
}

// secondGeneration has them all, and lacks the first generation's.
func secondGeneration() *generationHub {
	return &generationHub{system: `{"ActiveSystemVersion":"4.52.3-51e4355","HardwareGeneration":2}`,
		missing: map[string]bool{"/data/opentherm/": true, "/data/domain/Schedule": true}}
}

// until waits for cond, for a while.
func until(t *testing.T, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(end) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHubGeneration(t *testing.T) {
	store := NewStore()
	if hubGeneration(store) != 1 {
		t.Error("no System yet: assumed first generation")
	}
	for _, c := range []struct {
		system string
		want   int
	}{
		{`{"ActiveSystemVersion":"3.18.3"}`, 1},
		{`{"HardwareGeneration":2,"ActiveSystemVersion":"4.52.3"}`, 2},
		{`{"HardwareGeneration":0}`, 1},
		{`not json`, 1},
	} {
		store.set("System", []byte(c.system), 0)
		if got := hubGeneration(store); got != c.want {
			t.Errorf("%s: generation %d, want %d", c.system, got, c.want)
		}
	}
}

// TestSetupReportsHowTheHubIsReached: the About card learns from the setup
// endpoint whether the hub is reached over https and its certificate trusted.
func TestSetupReportsHowTheHubIsReached(t *testing.T) {
	hub := NewHub()
	hub.SetTarget("192.168.1.5", "hub-secret")
	ts := httptest.NewServer((&Server{hub: hub, store: NewStore(), configPath: "/somewhere/config.json"}).routes())
	t.Cleanup(ts.Close)
	about := func() map[string]any {
		t.Helper()
		res, err := http.Get(ts.URL + "/api/setup")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		if err := json.NewDecoder(res.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if got := about(); got["https"] != false || got["certTrusted"] != false || got["configPath"] != "/somewhere/config.json" || got["hasSecret"] != true {
		t.Errorf("before anything is known: %v", got)
	}
	hub.trust.remember("192.168.1.5", "https://192.168.1.5")
	hub.trust.setPin(strings.Repeat("0", 64))
	if got := about(); got["https"] != true || got["certTrusted"] != true {
		t.Errorf("once the hub is known to talk https: %v", got)
	}
}

// v2Outside are the paths outside the domain only second-generation hubs have.
func v2Outside() []string {
	var out []string
	for name := range outsideEveryV2 {
		out = append(out, sectionPath(name))
	}
	return out
}

// TestFirstGenerationIsAskedForNothingNew: in an hour of polling, a
// first-generation hub is never asked for what only the second generation has.
func TestFirstGenerationIsAskedForNothingNew(t *testing.T) {
	h := newDomainHub()
	h.domain["System"] = json.RawMessage(`{"ActiveSystemVersion":"3.18.3"}`)
	h.outside["/data/opentherm/"] = `{"Enabled":false}`
	_, store, clock := polling(t, h)
	advanceUntil(t, clock, firstGap, func() bool { return store.has("opentherm") })
	for i := 0; i < 120; i++ {
		clock.Advance(30 * time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	settled()
	for _, path := range v2Outside() {
		if n := h.asked(path); n != 0 {
			t.Errorf("a first-generation hub was asked for %s", path)
		}
	}
}

// TestSecondGenerationIsAskedForEverything: what a second-generation hub keeps
// outside the domain is read and kept; what it hasn't got shows as nothing.
func TestSecondGenerationIsAskedForEverything(t *testing.T) {
	h := newDomainHub()
	for _, path := range v2Outside() {
		h.outside[path] = `{"Enabled":true}`
	}
	_, store, clock := polling(t, h)
	advanceUntil(t, clock, firstGap, func() bool {
		for name := range outsideEveryV2 {
			if !store.has(name) {
				return false
			}
		}
		return true
	})
	if e, ok := store.Snapshot()["opentherm"]; ok {
		t.Errorf("a section the hub doesn't have is shown: %+v", e)
	}
}

// TestHubAPISecondGeneration: the proxy answers the second generation's
// sections from the cache, and keeps them apart from the domain.
func TestHubAPISecondGeneration(t *testing.T) {
	h := secondGeneration()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	hub := NewHub()
	hub.SetTarget(hostPort(srv.URL), "hub-secret")
	store := NewStore()
	for section, data := range map[string]string{
		"Room":            `[{"id":1,"Name":"Lounge"}]`,
		"System":          `{"HardwareGeneration":2}`,
		"Automation":      `[{"id":1,"Name":"Cosy"}]`,
		"openTherm":       `{"Enabled":true,"operatingMode":"NegotiatingOTplus"}`,
		"opentherm":       `{"FirstGeneration":true}`,
		"weather":         `{"Forecast":[{"id":1}],"Status":{}}`,
		"matter":          `{"running_state":"Starting"}`,
		"seasonalComfort": `{"Enabled":false}`,
	} {
		store.set(section, []byte(data), time.Second)
	}
	ts := httptest.NewServer((&Server{hub: hub, store: store, poller: NewPoller(hub, store), history: NewHistory(""), health: NewHealth(""), listen: "127.0.0.1:0"}).routes())
	t.Cleanup(ts.Close)

	get := func(path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("SECRET", "hub-secret")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for path, want := range map[string]string{
		"/data/openTherm/":            `{"Enabled":true,"operatingMode":"NegotiatingOTplus"}`,
		"/data/openTherm":             `{"Enabled":true,"operatingMode":"NegotiatingOTplus"}`,
		"/data/v2/openTherm/":         `{"Enabled":true,"operatingMode":"NegotiatingOTplus"}`,
		"/data/opentherm/":            `{"FirstGeneration":true}`,
		"/data/weather":               `{"Forecast":[{"id":1}],"Status":{}}`,
		"/data/weather/":              `{"Forecast":[{"id":1}],"Status":{}}`,
		"/data/matter/State":          `{"running_state":"Starting"}`,
		"/data/seasonalComfort":       `{"Enabled":false}`,
		"/data/domain/Automation":     `[{"id":1,"Name":"Cosy"}]`,
		"/data/v2/domain/Automation/": `[{"id":1,"Name":"Cosy"}]`,
	} {
		if status, body := get(path); status != 200 || body != want {
			t.Errorf("GET %s: HTTP %d %s, want cached %s", path, status, body, want)
		}
	}
	if len(h.asked()) != 0 {
		t.Errorf("cached paths reached the hub: %v", h.asked())
	}
	_, whole := get("/data/domain/")
	for _, want := range []string{`"Room":[`, `"Automation":[`, `"System":`} {
		if !strings.Contains(whole, want) {
			t.Errorf("the whole domain lacks %s: %s", want, whole)
		}
	}
	for _, not := range []string{"openTherm", "opentherm", "weather", "matter", "seasonalComfort"} {
		if strings.Contains(whole, not) {
			t.Errorf("the whole domain includes %s, which lives outside it: %s", not, whole)
		}
	}
	// /data/matter/ is not cached, as it holds the bridge's certificates: it
	// is the one request here that goes to the hub.
	if status, body := get("/data/matter/"); status != 200 || body != `{}` || !h.wasAsked("/data/matter/") {
		t.Errorf("GET /data/matter/: HTTP %d %s; want it forwarded to the hub", status, body)
	}
}
