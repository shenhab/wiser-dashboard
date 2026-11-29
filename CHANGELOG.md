# Changelog

What changed in each release of Wiser Dashboard. The newest is at the top. Versions follow
[semantic versioning](https://semver.org): a new feature raises the middle number, a fix the last one.

Every pull request that changes what users see adds a line under **Unreleased**; releasing moves those lines under the
new version's heading.

## 1.8.1 (2026-11-29)

### Fixed
- **The dashboard no longer gets the hub to lock everyone out.** Asked on with a secret it refuses, a hub stops
  accepting any secret, the right one included, for a while; the dashboard kept asking every second, so a changed
  secret on one install left every install, Home Assistant and Google Home without the hub. After a refusal it now
  stops asking, tries once after 1, 2, 5, 10 and then every 15 minutes, and says so at the top of the page with a
  way to the hub connection, where saving the secret tries again at once. Changes sent meanwhile get an answer at
  once (503, with when to try again) instead of reaching the hub. A hub that doesn't answer is tried less often too.

### Changed
- **About 5 requests a minute to the hub instead of about 150.** Rooms, temperatures, relays, hot water, devices
  and the rest of `/data/domain/` come from one request every 15 s (temperatures may now be up to 15 s old;
  changes still show at once); schedules, network, weather and the like are read on their own timetable, one at a
  time. Requests are at least 250 ms apart and background reads keep to 20 a minute. A hub that cuts the whole
  read off is read a collection at a time instead, as before (tried on the mock hub only: no such hub was at hand).

## 1.8.0 (2026-11-29)

### Added
- **Matter**: each room's thermostat shows whether the room is heating right now or idle; each room with a Wiser
  room thermostat gets a **"<Room> humidity"** sensor; and a **Boiler on** contact sensor opens while any heating
  channel's relay is on, for routines and notifications.
- **What second-generation hubs add.** Once a hub says it is of hardware generation 2, the dashboard reads the rest
  of what it serves, and Home Assistant gets it through the dashboard's `/data/` API like everything else: its 23
  other collections (automations, sensors, button panels, EV chargers, heat pumps, smoke alarms, lights, shutters,
  Zigbee groups, tariffs…), OpenTherm under its new spelling, its weather, the state and paired apps of its own
  Matter bridge, seasonal comfort and its services. All of it is under Advanced → Explorer & console. A
  first-generation hub is asked for none of it.
- **OpenTherm** card on the Devices page: whether the hub controls the boiler over OpenTherm and the room it
  follows; for second-generation hubs, also the flow temperature and on/off switch of each heating circuit and of
  hot water, and the boiler's readings and parameters.
- **What this hub supports** on the Devices page (Matter bridge, energy tariffs, Zigbee groups, seasonal comfort and
  the rest, as the hub reports them), and the state of the hub's own Matter bridge on the hub's card.
- **Hub settings** second-generation hubs carry: summer comfort, discomfort prevention, seasonal comfort and its
  two discomfort temperatures, hot water on or off for the whole system, and the cooling set-points where the hub
  can cool. Each is shown only where the hub reports it.
- **Rooms** show heating or cooling, and occupancy with its two set-points and delays where the room can sense it.
- **Outside temperature** on the home page, when the hub's weather service has one.
- Devices of the new kinds (lights, shutters, sensors, button panels, smoke alarms, EV chargers…) are named on the
  Devices page instead of shown by their hub code.

### Fixed
- **Matter**: rooms the bridge first saw after it was online (the hub unreachable at startup, or a new room) showed
  only their target in Google Home, Apple Home and Alexa, never their temperature.
- The page no longer rebuilds from scratch whenever the hub's data refreshes, which happens several times a minute.
  Only what changed is updated: a section you opened stays open, what you type keeps its place and its text (the
  hub's secret in the hub connection dialog included), and a tap made as the data refreshes isn't lost.

### Changed
- Controls are bigger and easier to hit everywhere: nothing smaller than 44px on phones and tablets, text no smaller
  than 13px (12px on chart labels and the phone's tab bar), dropdowns show their whole value instead of being cut off,
  and switches take a tap well beyond their track.
- **The Advanced tab is three groups instead of one row of eight.** **Settings** holds Hub settings, Waste guard,
  Alerts, Google Home and AI assistants; **System** holds Updates and about, Hub and network, and Hub connection;
  **Developer tools** holds Hub data and console. On a computer the menu stays beside the page; on a phone it's a list,
  so every page can be found (four of the eight used to be cut off), and tapping the tab again goes back to it.
- **Every raw hub field is in one place, Hub data and console, and is read-only until you edit it.** Updates and
  about (formerly System) and Hub and network (formerly Network) no longer go on with every field of every section as
  editable tables: values are shown as the hub reports them, true and false are no longer switches, and a field is
  changed only through its pencil. Hub and network also leaves out the cards a hub doesn't report, instead of showing
  dashes, and there's a way to find a section (a dropdown on a phone). Zone names moved from System to Hub settings.
- The messages about a hub's certificate point to **Hub connection** under Advanced instead of "the setup page".

## 1.7.0 (2026-11-27)

### Added
- **Waste guard** (off by default, Advanced → Waste guard). A room turned up by hand above its schedule, with no end
  chosen, may heat for 60 minutes (yours to set), then goes back to what its schedule last set, whoever turned it up:
  the Wiser app, a thermostat, Home Assistant, Google Home, an AI assistant or the dashboard. The schedule, comfort
  mode's early start, boosts and other timed changes, away mode, open windows and anything turned down are left alone.
  Rooms without a schedule go to a temperature you choose. Hot water switched on by hand works the same way.
  - **Watch only** mode logs what it would do, to try the rules first; an activity log shows what it saw and did.
  - **Keep for another hour** on the room card restarts the timer.
  - Alarms for a schedule that stays on longer than you allow and for too much heating in 24 hours, the figure shown
    large on the home page, plus a 14-day trend of the heating time in any 24 hours.
  - Alerts reach the dashboard, Home Assistant, and Google Home, Apple Home and Alexa through a **Heating alert**
    contact sensor (can be hidden), optional devices named with each alert that Google Home announces as they appear,
    and an optional **Heating hours (last 24h)** sensor that reads the hours as degrees.
  - AI assistants can see what the guard is doing.
  - The rules are in [docs/waste-guard.md](docs/waste-guard.md).
- After a restart or an update, the dashboard starts with the last data it had instead of an empty page while the hub
  answers.
- Hubs that refuse plain http and redirect to https (second-generation Wiser hubs) can be connected, and **Find hub**
  recognises them. Plain http is tried first, as before; when the hub redirects to https the dashboard switches and
  remembers. Such a hub signs its own certificate, so the dashboard pins it: the first time the hub proves it knows
  the secret, the certificate is saved and every later connection must show the same one. A hub replaced or reset
  shows another certificate, and is refused until it is saved again on the setup page. The dashboard finds out
  how a hub talks before sending it the secret, so the secret isn't sent over plain http to a hub that has https.

### Fixed
- A device the Matter bridge adds while the apps are connected (an alert text, a boost switch turned on in settings,
  the waste guard's sensors) shows as online in Google Home within a minute instead of offline until Google's next
  rediscovery (minutes to twenty): the bridge announces it as newly reachable, and a device added back keeps its
  endpoint number.
- The Matter bridge no longer logs "ignoring a bad line on stdin" twice at every start: the dashboard's first settings
  arrived before the bridge was ready and were kept, but the sync they asked for threw.
- When the hub can't be read (it refuses the secret, its certificate isn't trusted yet, or it doesn't answer), the
  page said "Reading your hub…" for good and hid every setting, including the hub connection that fixes it. The tabs
  that need the hub now say what is wrong and offer the hub connection, and Advanced stays available.
- Sections a hub doesn't have (second-generation hubs have neither Schedule nor opentherm) are no longer shown as
  errors.

### Changed
- The Matter bridge goes online only once the waste guard's devices are in place, so Google Home can reach them after
  a restart like the rooms.
- An option for the Matter bridge to ask the connected apps to subscribe again after a device is added or removed
  while online. Off by default: Google Home does subscribe again within a minute, but in our tests that didn't change
  how long a new device showed as offline (3 to 20 minutes, Google's own registration).

- `WISER_MATTER_LOG=debug` (or `info`) in the environment makes the Matter bridge log what the apps ask it.

### Build
- The Matter bridge's test controller (matter.js) subscribes again within half a minute of the bridge announcing a
  restart, instead of waiting out its subscription timeout; a patch to matter.js until the fix is released.

## 1.6.0 (2026-10-22)

### Added
- **Add a device** wizard (beta): pairing mode, the new device found, made to blink, and attached to a room (a new one
  if needed), with the hub's acceptance checked. Identify now switches itself off after a while. (#11)

## 1.5.3 (2026-10-22)

### Fixed
- The Google Home page shows "Paired" whenever a controller holds a pairing. (#10)

## 1.5.2 (2026-10-22)

### Fixed
- The copy buttons work when the dashboard is opened over plain HTTP. (#9)

## 1.5.1 (2026-10-22)

### Fixed
- The MCP server reports away mode from the hub's own flag. (#8)

## 1.5.0 (2026-10-22)

### Added
- Releases are signed, and the updater refuses anything unsigned. (#7)

## 1.4.0 (2026-10-22)

### Added
- The dashboard shows its version and new releases, and updates with one click, or by itself if you opt in. (#6)

## 1.3.2 (2026-10-22)

### Added
- One-line installers for Linux, macOS and Windows. (#5)

### Fixed
- Matter switches act on the controller's commands, and hub readings older than a command are ignored. (#4)

## 1.3.1 (2026-10-22)

### Fixed
- Durations no longer show as "1h 60m". (#3)

### Docs
- The README is now a product overview, with screenshots, and there's a CONTRIBUTING guide and the MIT licence.
  (#1, #2)

## 1.3.0 (2026-10-22)

### Added
- An MCP server, so Claude and other AI assistants can read and control the heating.

## 1.2.0 (2026-10-22)

### Added
- Per-room heating boost switches in Google Home, Apple Home and Alexa.

## 1.1.1 (2026-10-22)

### Added
- `open-firewall.sh` opens the ports the dashboard needs to the local network.
- A cross-platform build script: `go run ./tools/build`.

### Fixed
- The systemd unit allows setrlimit.
- The build reinstalls the Matter bridge's dependencies when Bun can't run.

### Build
- CI publishes only the release archives.

## 1.1.0 (2026-10-22)

### Added
- A built-in Matter bridge for Google Home, Apple Home and Alexa.

### Build
- Matter tests on macOS CI runners.

## 1.0.2 (2026-10-22)

### Added
- A hardened systemd unit for Linux.

## 1.0.1 (2026-10-22)

### Build
- CI checks with the current Go and uses the Node 24 versions of the actions.

## 1.0.0 (2026-10-22)

### Added
- The Wiser heating dashboard: rooms, hot water, schedules and quick actions, talking to the hub locally.
- Hub settings, alerts, boiler cycles, warm-up times and hub health.
- A hub-compatible API for Home Assistant, answered from the dashboard's cache.
- CI, and release builds for Linux, macOS and Windows.
