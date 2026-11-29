package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The Home Assistant Wiser integration reads /data/v2/domain/ in one request,
// which the first-generation hub can't serve (it stalls at ~2.7 KB). The
// dashboard answers the same API under /data/: the big reads come from the
// poller's cache, everything else is forwarded to the hub. Point Home
// Assistant at the dashboard's address and port, with the hub's own secret.
// Second-generation hubs serve both generations' sections the same way: the
// new collections are domain sections like the rest, and what they keep
// outside them is cached here too.

// cachedPaths are answered from the cache instead of the hub. A path is looked
// up with a trailing slash, so /data/weather and /data/weather/ share an entry.
// /data/matter/ is deliberately absent: it holds the bridge's certificates.
var cachedPaths = map[string]string{
	"/data/network/":              "network",
	"/data/schedules/":            "schedules",
	"/data/opentherm/":            "opentherm", // the first generation's spelling
	"/data/openTherm/":            "openTherm", // and the second's
	"/data/status/":               "status",
	"/data/weather/":              "weather",
	"/data/weather/Forecast/":     "weatherForecast",
	"/data/matter/State/":         "matter",
	"/data/matter/JoinedFabrics/": "matterFabrics",
	"/data/services/":             "services",
	"/data/seasonalComfort/":      "seasonalComfort",
	"/data/featureflags/":         "featureflags",
}

// notDomain are cached sections that live outside /data/domain/.
var notDomain = func() map[string]bool {
	m := map[string]bool{}
	for _, section := range cachedPaths {
		m[section] = true
	}
	return m
}()

// staleAfter is how old the cached rooms may be before the API reports the hub
// as unavailable instead of serving old readings.
const staleAfter = 5 * time.Minute

func (s *Server) serveHubAPI(w http.ResponseWriter, r *http.Request) {
	_, secret := s.hub.Target()
	if secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("SECRET")), []byte(secret)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"Error": "Unauthorized"})
		return
	}
	// /data/v2/... and /data/... are the same API on this hub.
	path := "/data/" + strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/data/"), "v2/")

	if r.Method == http.MethodGet {
		if path == "/data/domain/" || path == "/data/domain" {
			b, err := s.domainJSON()
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"Error": err.Error()})
				return
			}
			writeRaw(w, http.StatusOK, b)
			return
		}
		name := cachedPaths[strings.TrimSuffix(path, "/")+"/"]
		if section, id, ok := parseDomainPath(path); ok && id < 0 {
			name = section
		}
		if e, ok := s.store.Snapshot()[name]; ok && e.Data != nil && time.Since(e.Fetched) < staleAfter {
			writeRaw(w, http.StatusOK, e.Data)
			return
		}
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"Error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	// The Matter bridge marks its requests; anything else here (Home
	// Assistant) is outside the dashboard, for the waste guard.
	if r.Header.Get("X-Wiser-Client") == "matter" {
		ctx = withSource(ctx, "matter")
	}
	res := s.forward(ctx, r.Method, path, body)
	var paused *PausedError
	if errors.As(res.Err, &paused) {
		// Nothing reached the hub: say when it will be tried again.
		wait := max(time.Second, paused.Until.Sub(s.hub.now()))
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"Error": res.Err.Error()})
		return
	}
	if res.Err != nil && res.Status == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]string{"Error": "hub: " + res.Err.Error()})
		return
	}
	writeRaw(w, res.Status, res.Body)
}

// domainJSON rebuilds the hub's full /data/domain/ reply from the sections the
// poller fetched one at a time.
func (s *Server) domainJSON() ([]byte, error) {
	snap := s.store.Snapshot()
	room := snap["Room"]
	if room.Data == nil || snap["System"].Data == nil {
		return nil, errors.New("still loading data from the hub")
	}
	if age := time.Since(room.Fetched); age > staleAfter {
		return nil, fmt.Errorf("no fresh data from the hub for %s", age.Round(time.Second))
	}
	out := make(map[string]json.RawMessage, len(snap))
	for name, e := range snap {
		if e.Data != nil && !notDomain[name] {
			out[name] = e.Data
		}
	}
	return json.Marshal(out)
}

func writeRaw(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}
