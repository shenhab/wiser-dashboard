package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Entry is the latest copy of one hub endpoint.
type Entry struct {
	Data    json.RawMessage `json:"data,omitempty"`
	Fetched time.Time       `json:"fetched"`
	Error   string          `json:"error,omitempty"`
	Millis  int64           `json:"ms"`
	// Restored marks data loaded from before a restart; it's cleared when the
	// hub next answers for this section.
	Restored bool `json:"restored,omitempty"`
}

type Store struct {
	mu      sync.RWMutex
	entries map[string]*Entry
	cutOff  time.Time // when the hub last cut the whole read of /data/domain/ off
}

// CutOff is when the hub last cut the whole read of the domain off (zero: it
// hasn't, or it has served it whole since).
func (s *Store) CutOff() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cutOff
}

func (s *Store) setCutOff(at time.Time) {
	s.mu.Lock()
	s.cutOff = at
	s.mu.Unlock()
}

func NewStore() *Store { return &Store{entries: map[string]*Entry{}} }

func (s *Store) Snapshot() map[string]Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Entry, len(s.entries))
	for k, v := range s.entries {
		out[k] = *v
	}
	return out
}

func (s *Store) Clear() {
	s.mu.Lock()
	s.entries = map[string]*Entry{}
	s.cutOff = time.Time{}
	s.mu.Unlock()
}

// has reports whether the hub has answered for a section.
func (s *Store) has(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.entries[name] != nil && s.entries[name].Data != nil
}

func (s *Store) set(name string, data []byte, dur time.Duration) {
	s.mu.Lock()
	s.entries[name] = &Entry{Data: append(json.RawMessage(nil), data...), Fetched: time.Now(), Millis: dur.Milliseconds()}
	s.mu.Unlock()
}

// drop forgets a section the hub no longer has.
func (s *Store) drop(name string) {
	s.mu.Lock()
	delete(s.entries, name)
	s.mu.Unlock()
}

// setError keeps the last good data so the UI does not go blank on a glitch.
func (s *Store) setError(name, msg string) {
	s.mu.Lock()
	e := s.entries[name]
	if e == nil {
		e = &Entry{}
		s.entries[name] = e
	}
	e.Error = msg
	s.mu.Unlock()
}

// MergeWrite folds the hub's reply to a PATCH on /data/domain/<Section>[/<id>]
// into the cache, so the UI reflects a command without waiting for a poll.
// It returns the section that should be re-fetched instead when it can't merge.
func (s *Store) MergeWrite(path string, reply []byte) (refresh string) {
	section, id, ok := parseDomainPath(path)
	if !ok {
		if strings.HasPrefix(path, "/data/schedules/") && s.mergeSchedule(path, reply) {
			return ""
		}
		return sectionFor(path)
	}
	if !json.Valid(reply) {
		return section
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[section]
	if e == nil {
		return section
	}
	if id < 0 {
		if len(reply) > 0 && reply[0] == '{' && len(e.Data) > 0 && e.Data[0] == '{' {
			e.Data = append(json.RawMessage(nil), reply...)
			return ""
		}
		return section
	}
	var items []json.RawMessage
	if json.Unmarshal(e.Data, &items) != nil {
		return section
	}
	for i, it := range items {
		if itemID(it) == id {
			items[i] = append(json.RawMessage(nil), reply...)
			if b, err := json.Marshal(items); err == nil {
				e.Data = b
				return ""
			}
		}
	}
	return section
}

// mergeSchedule folds the reply to a PATCH on /data/schedules/<Type>/<id> into
// the cached schedule list.
func (s *Store) mergeSchedule(path string, reply []byte) bool {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(path, "/data/schedules/"), "/"), "/")
	if len(parts) != 2 || !json.Valid(reply) {
		return false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || itemID(reply) != id {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries["schedules"]
	if e == nil {
		return false
	}
	var all map[string]json.RawMessage
	var items []json.RawMessage
	if json.Unmarshal(e.Data, &all) != nil || json.Unmarshal(all[parts[0]], &items) != nil {
		return false
	}
	for i, it := range items {
		if itemID(it) == id {
			items[i] = append(json.RawMessage(nil), reply...)
			b, err := json.Marshal(items)
			if err != nil {
				return false
			}
			all[parts[0]] = b
			if b, err = json.Marshal(all); err != nil {
				return false
			}
			e.Data = b
			return true
		}
	}
	return false
}

// itemID returns an item's "id", or -1 if it has none.
func itemID(raw json.RawMessage) int64 {
	var head struct {
		ID *int64 `json:"id"`
	}
	if json.Unmarshal(raw, &head) != nil || head.ID == nil {
		return -1
	}
	return *head.ID
}

// sectionFor names the cached section a hub path belongs to.
func sectionFor(path string) string {
	for _, o := range outsideDomain {
		if strings.HasPrefix(path, o.prefix) {
			return o.section
		}
	}
	if strings.HasPrefix(path, "/data/domain/") {
		return strings.SplitN(strings.TrimPrefix(path, "/data/domain/"), "/", 2)[0]
	}
	return ""
}

// outsideDomain maps what a hub keeps outside /data/domain/ to the sections
// they are kept as, longest prefix first: /data/weather/Forecast before
// /data/weather/.
var outsideDomain = []struct{ prefix, section string }{
	{"/data/weather/Forecast", "weatherForecast"},
	{"/data/weather", "weather"},
	{"/data/schedules", "schedules"},
	{"/data/network", "network"},
	{"/data/opentherm", "opentherm"},
	{"/data/openTherm", "openTherm"},
	{"/data/status", "status"},
	{"/data/matter/JoinedFabrics", "matterFabrics"},
	{"/data/matter/State", "matter"},
	{"/data/services", "services"},
	{"/data/seasonalComfort", "seasonalComfort"},
	{"/data/featureflags", "featureflags"},
}

// parseDomainPath accepts /data/domain/Room and /data/domain/Room/2.
// id is -1 for a whole section. Deeper paths are not mergeable.
func parseDomainPath(path string) (section string, id int64, ok bool) {
	rest, found := strings.CutPrefix(path, "/data/domain/")
	if !found {
		return "", 0, false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch len(parts) {
	case 1:
		return parts[0], -1, parts[0] != ""
	case 2:
		n, err := strconv.ParseInt(parts[1], 10, 64)
		return parts[0], n, err == nil
	}
	return "", 0, false
}

// sectionPath is where a section is read on the hub.
func sectionPath(name string) string {
	switch name {
	case "network":
		return "/data/network/"
	case "schedules":
		return "/data/schedules/"
	case "opentherm":
		return "/data/opentherm/"
	case "status":
		return "/data/status/"
	case "openTherm":
		// The second generation's spelling; the first generation's is above.
		return "/data/openTherm/"
	case "weather":
		return "/data/weather/"
	case "weatherForecast":
		return "/data/weather/Forecast"
	case "matter":
		// Only the bridge's state, and below its fabrics: /data/matter/ also
		// holds Certificates, which is no business of the dashboard's.
		return "/data/matter/State"
	case "matterFabrics":
		return "/data/matter/JoinedFabrics"
	case "services":
		return "/data/services/"
	case "seasonalComfort":
		return "/data/seasonalComfort"
	case "featureflags":
		return "/data/featureflags"
	}
	// Never "/data/domain/" itself: this hub stalls on responses over ~2.7 KB.
	return "/data/domain/" + name
}

var (
	fastSections   = []string{"Room", "HeatingChannel", "HotWater", "RoomStat"}
	mediumSections = []string{"Device", "System"}
	slowSections   = []string{"schedules", "Schedule", "network", "Zigbee", "Cloud", "SmartValve", "SmartPlug", "opentherm", "status"}
	// Sections other Wiser hubs may have; probed once, kept if the hub answers.
	extraCandidates = []string{"UpgradeInfo", "DeviceCapabilityMatrix", "Shutter", "Light", "Moment",
		"LightSchedule", "ShutterSchedule", "SmartSensor", "PowerTagE", "Equipment", "Bridge"}
	// What second-generation hubs add (hardware generation 2, firmware 4.x):
	// the rest of their 41 domain collections, and what they keep outside
	// them. OpenTherm is theirs under its new spelling, as opentherm above is
	// the first generation's. Probed like the other candidates.
	v2Candidates = []string{"Airzone", "Automation", "BinarySensor", "BoilerControl", "BoilerInterface", "ButtonPanel",
		"EVSE", "FanController", "FeatureCapability", "HeatPump", "HeatingActuator", "LightMotionSensor", "OnOffActuator",
		"OutdoorMotionSensor", "PTC", "PTE", "SmokeAlarmDevice", "Tariffs", "ThresholdSensor", "UIConfiguration",
		"UnderFloorHeating", "Weather", "ZigbeeGroup",
		"openTherm", "weather", "weatherForecast", "matter", "matterFabrics", "seasonalComfort", "featureflags", "services"}
)

// hubGeneration is the hub's hardware generation, from its System section: 1
// unless the hub says otherwise.
func hubGeneration(store *Store) int {
	var sys struct{ HardwareGeneration int }
	if json.Unmarshal(store.Snapshot()["System"].Data, &sys) != nil || sys.HardwareGeneration < 1 {
		return 1
	}
	return sys.HardwareGeneration
}
