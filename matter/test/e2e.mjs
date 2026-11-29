// End-to-end test for wiser-matter, with no real hub involved:
//   mock dashboard /data/ API  <-  wiser-matter (compiled)  <-  Matter controller
// The controller pairs over the local network like Google Home would, then
// reads the rooms and sends commands; the mock records what reaches the "hub".
//
//   node test/e2e.mjs path/to/wiser-matter
import { Environment, Logger, LogLevel } from "@matter/main";
import { BooleanState, BridgedDeviceBasicInformation, GeneralCommissioning, OnOff, RelativeHumidityMeasurement, TemperatureMeasurement, Thermostat } from "@matter/main/clusters";
import { ManualPairingCodeCodec } from "@matter/main/types";
import { CommissioningController } from "@project-chip/matter.js";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

const BIN = process.argv[2] ?? "dist/wiser-matter";
const SECRET = "test-secret";
const PORT = 18080;
const MATTER_PORT = 5560;
// The controller's subscription and session events, kept for the report on a failure.
Logger.level = LogLevel.INFO;
const controllerLog = [];
Logger.destinations.default.write = text => {
    if (/WARN|ERROR|Subscription|Session|session|Peer|Closed|probe|Resumed|offline|online/.test(text)) {
        controllerLog.push(text);
        if (controllerLog.length > 80) controllerLog.shift();
    }
};

let failures = 0;
function check(name, ok, detail = "") {
    console.log(`${ok ? "PASS" : "FAIL"}  ${name}${detail ? "  (" + detail + ")" : ""}`);
    if (!ok) failures++;
}
const sleep = ms => new Promise(r => setTimeout(r, ms));
async function until(fn, ms = 20_000) {
    const end = Date.now() + ms;
    while (Date.now() < end) {
        const v = await fn();
        if (v) return v;
        await sleep(250);
    }
    return undefined;
}

// ---------------------------------------------------------------- mock dashboard
const domain = {
    System: {},
    Room: [
        { id: 1, Name: "Upper Floor", CalculatedTemperature: 195, CurrentSetPoint: -200, RoomStatId: 7, PercentageDemand: 0, ControlOutputState: "Off" },
        { id: 2, Name: "Ground Floor", CalculatedTemperature: 201, CurrentSetPoint: 200, PercentageDemand: 45, ControlOutputState: "On" },
    ],
    // Only Upper Floor has a room thermostat, so only it gets a humidity sensor.
    RoomStat: [{ id: 7, MeasuredTemperature: 195, MeasuredHumidity: 59 }],
    HeatingChannel: [{ id: 1, Name: "Channel 1", RoomIds: [1, 2], HeatingRelayState: "Off" }],
    HotWater: [{ id: 2, WaterHeatingState: "Off" }],
};
// Devices: 2 rooms, 2 boosts, hot water, Upper Floor humidity, Boiler on.
const DEVICES = 7;
const patches = [];
let unauthorized = 0;
// A slow hub: readings are captured when asked and answered later, like a real
// hub's would be, so a reply can arrive after a command with the old state.
let readDelay = 0;
let readsInFlight = 0;
const mock = createServer((req, res) => {
    if (req.headers.secret !== SECRET) {
        unauthorized++;
        res.writeHead(401).end('{"Error":"Unauthorized"}');
        return;
    }
    let body = "";
    req.on("data", c => (body += c));
    req.on("end", () => {
        if (req.method === "GET" && req.url === "/data/domain/") {
            const reading = JSON.stringify(domain);
            readsInFlight++;
            setTimeout(() => {
                readsInFlight--;
                res.writeHead(200, { "Content-Type": "application/json" }).end(reading);
            }, readDelay);
            return;
        }
        const m = req.url.match(/^\/data\/domain\/(Room|HotWater)\/(\d+)$/);
        if (req.method === "PATCH" && m) {
            const data = JSON.parse(body);
            patches.push({ path: req.url, data, client: req.headers["x-wiser-client"] });
            const item = domain[m[1]].find(x => x.id === Number(m[2]));
            const ov = data.RequestOverride;
            if (m[1] === "Room" && ov.Type === "None") {
                // back to the schedule, which says 20° in this mock
                Object.assign(item, { CurrentSetPoint: 200, OverrideType: "None", OverrideTimeoutUnixTime: 0 });
            } else if (m[1] === "Room") {
                item.CurrentSetPoint = ov.SetPoint;
                item.OverrideType = "Manual";
                item.OverrideTimeoutUnixTime = ov.DurationMinutes ? Math.floor(Date.now() / 1000) + ov.DurationMinutes * 60 : 0;
            }
            else item.WaterHeatingState = ov.SetPoint > 0 ? "On" : "Off";
            res.writeHead(200).end(JSON.stringify(item));
            return;
        }
        res.writeHead(404).end();
    });
});
await new Promise(r => mock.listen(PORT, "127.0.0.1", r));

// ---------------------------------------------------------------- the bridge
const storage = mkdtempSync(join(tmpdir(), "wiser-matter-test-"));
let bridgeLog = "";
const statuses = [];
function startBridge() {
    const b = spawn(BIN, ["--state-dir", join(storage, "bridge"), "--udp-port", String(MATTER_PORT)], {
        stdio: ["pipe", "pipe", "pipe"],
    });
    b.stderr.on("data", d => (bridgeLog += d));
    createInterface({ input: b.stdout }).on("line", l => statuses.push(JSON.parse(l)));
    return b;
}
async function stopBridge(b) {
    b.stdin.end();
    return Promise.race([new Promise(r => b.on("exit", r)), sleep(10_000).then(() => "timeout")]);
}
let bridge = startBridge();
// The waste guard is off: no guard devices, and nothing to wait for.
bridge.stdin.write(JSON.stringify({ alert: { enabled: false, on: false } }) + "\n");
// First a wrong secret, to check it is refused, then the right one.
bridge.stdin.write(JSON.stringify({ url: `http://127.0.0.1:${PORT}`, secret: "wrong" }) + "\n");
await until(() => unauthorized > 0, 10_000);
check("wrong secret is refused by the API", unauthorized > 0);
bridge.stdin.write(JSON.stringify({ secret: SECRET }) + "\n");

const first = await until(() => statuses.find(s => s.devices >= DEVICES), 60_000);
check("bridge starts and reports pairing codes", !!first?.manualCode, first && `manual ${first.manualCode}, ${first.devices} devices`);
if (!first) {
    console.log(bridgeLog);
    process.exit(1);
}
check("bridge starts unpaired", first.commissioned === false);

// Without mDNS (macOS CI runners can't grant Local Network permission) a
// controller can't pair, so stop after checking that the bridge runs.
if (process.env.MATTER_TEST_STARTUP_ONLY) {
    const code = await stopBridge(bridge);
    check("bridge exits when the dashboard goes away", code === 0, `exit ${code}`);
    mock.close();
    rmSync(storage, { recursive: true, force: true });
    console.log(failures ? `\n${failures} FAILED` : "\nALL PASSED (startup only)");
    process.exit(failures ? 1 : 0);
}

// ---------------------------------------------------------------- the controller
const env = Environment.default;
env.vars.set("storage.path", join(storage, "controller"));
const controller = new CommissioningController({
    environment: { environment: env, id: "controller" },
    autoConnect: false,
    adminFabricLabel: "e2e test",
});
await controller.start();

const { passcode, longDiscriminator, shortDiscriminator } = ManualPairingCodeCodec.decode(first.manualCode);
const nodeId = await controller.commissionNode({
    commissioning: {
        regulatoryLocation: GeneralCommissioning.RegulatoryLocationType.IndoorOutdoor,
        regulatoryCountryCode: "XX",
    },
    discovery: {
        identifierData: longDiscriminator !== undefined ? { longDiscriminator } : { shortDiscriminator },
        discoveryCapabilities: { onIpNetwork: true },
    },
    passcode,
});
check("controller pairs with the bridge (found over mDNS)", !!nodeId);

const node = await controller.getNode(nodeId);
node.connect();
await until(() => node.initialized, 30_000);
const paired = await until(() => statuses.findLast(s => s.commissioned && s.fabrics?.length), 10_000);
check("bridge reports it is paired", !!paired, paired && `fabric "${paired.fabrics[0].label}"`);

async function byName(name) {
    for (const d of node.getDevices().flatMap(d => [d, ...d.getChildEndpoints()])) {
        const info = d.getClusterClient(BridgedDeviceBasicInformation.Cluster);
        // While the controller rebuilds its view after subscribing again, an endpoint can still be initializing and
        // reading it throws: skip it, the caller's until() asks again.
        try {
            if (info && (await info.getNodeLabelAttribute()) === name) return d;
        } catch {}
    }
}
const upper = await byName("Upper Floor");
const ground = await byName("Ground Floor");
const hw = await byName("Hot water");
check("rooms and hot water appear as devices", !!(upper && ground && hw));
const upperBoost = await byName("Upper Floor heating boost");
const groundBoost = await byName("Ground Floor heating boost");
check("each room has a heating boost switch", !!(upperBoost && groundBoost));

const tUpper = upper.getClusterClient(Thermostat.Cluster);
const tGround = ground.getClusterClient(Thermostat.Cluster);
const hwOnOff = hw.getClusterClient(OnOff.Cluster);

check("room temperature", (await tUpper.getLocalTemperatureAttribute(true)) === 1950, `${await tUpper.getLocalTemperatureAttribute(true)}`);
check("room that is off shows Off", (await tUpper.getSystemModeAttribute(true)) === Thermostat.SystemMode.Off);
check(
    "room that is on shows Heat at 20°",
    (await tGround.getSystemModeAttribute(true)) === Thermostat.SystemMode.Heat &&
        (await tGround.getOccupiedHeatingSetpointAttribute(true)) === 2000,
);
check("hot water shows off", (await hwOnOff.getOnOffAttribute(true)) === false);
check("a room drawing heat shows Heating", (await tGround.getThermostatRunningStateAttribute(true))?.heat === true);
check("a room not drawing heat shows idle", (await tUpper.getThermostatRunningStateAttribute(true))?.heat === false);
const upperHumidity = (await byName("Upper Floor humidity"))?.getClusterClient(RelativeHumidityMeasurement.Cluster);
const humidity = () => upperHumidity?.getMeasuredValueAttribute(true).catch(() => undefined);
check("a room thermostat's humidity is a humidity sensor", (await humidity()) === 5900, `${await humidity()}`);
check("a room without a room thermostat has no humidity sensor", !(await byName("Ground Floor humidity")));
const boiler = (await byName("Boiler on"))?.getClusterClient(BooleanState.Cluster);
const boilerClosed = () => boiler?.getStateValueAttribute(true).catch(() => undefined);
check("Boiler on reads closed while no heating relay is on", (await boilerClosed()) === true, `${await boilerClosed()}`);

// Commands
patches.length = 0;
await tGround.setOccupiedHeatingSetpointAttribute(2150);
let p = await until(() => patches.find(x => x.path === "/data/domain/Room/2"));
check(
    "setpoint 21.5° reaches the hub",
    p?.data.RequestOverride.Type === "Manual" && p?.data.RequestOverride.SetPoint === 215,
    JSON.stringify(p?.data),
);

patches.length = 0;
await tGround.setOccupiedHeatingSetpointAttribute(2200);
await tGround.setOccupiedHeatingSetpointAttribute(2250);
await sleep(3_000);
check("quick presses send only the last setpoint", patches.length === 1 && patches[0].data.RequestOverride.SetPoint === 225, JSON.stringify(patches.map(x => x.data.RequestOverride.SetPoint)));

patches.length = 0;
await tUpper.setSystemModeAttribute(Thermostat.SystemMode.Heat);
p = await until(() => patches.find(x => x.path === "/data/domain/Room/1"));
check("turning a room on sets a manual setpoint", p?.data.RequestOverride.SetPoint > 0, JSON.stringify(p?.data));

patches.length = 0;
await tGround.setSystemModeAttribute(Thermostat.SystemMode.Off);
p = await until(() => patches.find(x => x.path === "/data/domain/Room/2"));
check("turning a room off sends -200", p?.data.RequestOverride.SetPoint === -200, JSON.stringify(p?.data));

patches.length = 0;
await hwOnOff.on();
p = await until(() => patches.find(x => x.path === "/data/domain/HotWater/2"));
check(
    "hot water on = 30 min boost",
    p?.data.RequestOverride.SetPoint === 1100 && p?.data.RequestOverride.DurationMinutes === 30,
    JSON.stringify(p?.data),
);
patches.length = 0;
await hwOnOff.off();
p = await until(() => patches.find(x => x.path === "/data/domain/HotWater/2"));
check("hot water off", p?.data.RequestOverride.SetPoint === -200, JSON.stringify(p?.data));

// Saying "on" again while it's on restarts the boost (the command counts, not the state).
await hwOnOff.on();
await until(() => patches.some(x => x.path === "/data/domain/HotWater/2" && x.data.RequestOverride.SetPoint === 1100));
patches.length = 0;
await hwOnOff.on();
p = await until(() => patches.find(x => x.path === "/data/domain/HotWater/2"));
check("hot water on again restarts the boost", p?.data.RequestOverride.DurationMinutes === 30, JSON.stringify(p?.data));

// On then straight away off, while a slow hub reading taken before both is on its way:
// the old reading must not undo the "on", or the "off" would be lost.
readDelay = 3000;
for (let i = 0; i < 3; i++) {
    await until(() => readsInFlight > 0, 15_000);
    patches.length = 0;
    await hwOnOff.on();
    await hwOnOff.off();
    await until(() => patches.filter(x => x.path === "/data/domain/HotWater/2").length >= 2, 15_000);
    const sent = patches.filter(x => x.path === "/data/domain/HotWater/2").map(x => x.data.RequestOverride.SetPoint);
    check(`on then off during a slow hub reading reaches the hub (try ${i + 1})`, JSON.stringify(sent) === "[1100,-200]", JSON.stringify(sent));
    await sleep(4_000);
}
readDelay = 0;

// Heating boost switches: on = current temperature + 3° for 30 min, off = back to schedule.
const gBoost = groundBoost.getClusterClient(OnOff.Cluster);
const uBoost = upperBoost.getClusterClient(OnOff.Cluster);
check("boost switch starts off", (await gBoost.getOnOffAttribute(true)) === false);
Object.assign(domain.Room[1], { CalculatedTemperature: 183, CurrentSetPoint: 200, OverrideType: "None", OverrideTimeoutUnixTime: 0 });
await sleep(6_000); // let the bridge see the new room state
patches.length = 0;
await gBoost.on();
p = await until(() => patches.find(x => x.path === "/data/domain/Room/2"));
check(
    "boost: 18.3° + 3° = 21.5° (half-degree steps) for 30 min",
    p?.data.RequestOverride.SetPoint === 215 && p?.data.RequestOverride.DurationMinutes === 30 && p?.data.RequestOverride.Type === "Manual",
    JSON.stringify(p?.data),
);
const shownOn = await until(async () => (await gBoost.getOnOffAttribute(true)) === true, 40_000);
check("boost switch shows on while the hub is boosting", !!shownOn);
patches.length = 0;
await gBoost.off();
p = await until(() => patches.find(x => x.path === "/data/domain/Room/2"));
check("boost off: back to schedule", p?.data.RequestOverride.Type === "None", JSON.stringify(p?.data));

// A boost never lowers a higher target.
Object.assign(domain.Room[0], { CalculatedTemperature: 190, CurrentSetPoint: 240, OverrideType: "None", OverrideTimeoutUnixTime: 0 });
await sleep(6_000);
patches.length = 0;
await uBoost.on();
p = await until(() => patches.find(x => x.path === "/data/domain/Room/1"));
check("boost keeps a higher target (24° stays 24°)", p?.data.RequestOverride.SetPoint === 240, JSON.stringify(p?.data));

// A boost that ends on the hub turns the switch off by itself.
domain.Room[0].OverrideTimeoutUnixTime = Math.floor(Date.now() / 1000) - 1;
domain.Room[0].OverrideType = "None";
const endedOff = await until(async () => (await uBoost.getOnOffAttribute(true)) === false, 60_000);
check("boost switch turns off when the boost ends", !!endedOff);

// Settings from the dashboard: length, increase, and which rooms get a switch.
bridge.stdin.write(JSON.stringify({ boost: { minutes: 60, delta: 20, off: { 1: true } } }) + "\n");
const removed = await until(() => statuses.findLast(s => s.devices === DEVICES - 1), 20_000);
check("turning a room's switch off in settings removes it", !!removed);
patches.length = 0;
await gBoost.on();
p = await until(() => patches.find(x => x.path === "/data/domain/Room/2"));
check("new settings apply: +2° for 60 min", p?.data.RequestOverride.DurationMinutes === 60 && p?.data.RequestOverride.SetPoint === 205, JSON.stringify(p?.data));
bridge.stdin.write(JSON.stringify({ boost: { minutes: 30, delta: 30, off: {} } }) + "\n");
const back = await until(() => statuses.findLast(s => s.devices === DEVICES), 20_000);
check("turning it back on brings the switch back", !!back);
const upperBoostAgain = await until(async () => { const d = await byName("Upper Floor heating boost"); return d && d.number !== upperBoost.number ? null : d; }, 60_000);
check("the switch comes back with the same endpoint number", upperBoostAgain?.number === upperBoost.number, `${upperBoost.number} -> ${upperBoostAgain?.number}`);

check("the bridge marks its requests for the waste guard", patches.every(x => x.client === "matter"), JSON.stringify(patches.map(x => x.client)));

// The waste guard's Heating alert: a contact sensor, closed normally, open on an alert.
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: false } }) + "\n");
check("turning the waste guard on adds the Heating alert", !!(await until(() => statuses.findLast(s => s.devices === DEVICES + 1), 20_000)));
const alertDev = await until(() => byName("Heating alert"), 60_000);
const alertState = alertDev?.getClusterClient(BooleanState.Cluster);
check("Heating alert reads closed with no alert", !!(await until(async () => alertState && (await alertState.getStateValueAttribute(true)) === true, 20_000)), alertDev ? "" : "controller didn't see the device");
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: true } }) + "\n");
check("an alert opens the Heating alert", !!(await until(async () => (await alertState?.getStateValueAttribute(true)) === false, 20_000)));
// Options: alert texts as device names, and the 24 hours' heating as a temperature.
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: true, texts: [{ id: "a1", text: "Lounge back to 16°" }], hours: 13.3 } }) + "\n");
check("alert text and hours devices are added", !!(await until(() => statuses.findLast(s => s.devices === DEVICES + 3), 20_000)));
check("an alert text device is named with the alert", !!(await until(() => byName("Lounge back to 16°"), 60_000)));
check("the bridge asks controllers to subscribe again after adding devices", !!(await until(() => bridgeLog.includes("controller session(s) to subscribe again"), 10_000)));
const hoursDev = await until(() => byName("Heating hours (last 24h)"), 60_000);
const hoursTemp = hoursDev?.getClusterClient(TemperatureMeasurement.Cluster);
check("the hours sensor shows 13.3 h as 13.3°", (await hoursTemp?.getMeasuredValueAttribute(true)) === 1330, String(await hoursTemp?.getMeasuredValueAttribute(true)));
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: true, texts: [{ id: "b2", text: "Heating over 12h in 24h" }], hours: 14 } }) + "\n");
check("a new alert replaces the text device", !!(await until(async () => (await byName("Heating over 12h in 24h")) && !(await byName("Lounge back to 16°")), 30_000)));
// The same text again, as a new occurrence: a new device, so the apps announce it.
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: true, texts: [{ id: "c3", text: "Heating over 12h in 24h" }], hours: 14 } }) + "\n");
check("a repeat of the same alert is a new device", !!(await until(() => bridgeLog.includes("removed alert text device alert-text-b2") && bridgeLog.includes("added alert text device"), 20_000)));
// Only the alert texts, without the permanent Heating alert.
bridge.stdin.write(JSON.stringify({ alert: { enabled: false, on: true, texts: [{ id: "c3", text: "Heating over 12h in 24h" }], hours: 14 } }) + "\n");
check("the Heating alert can be hidden while alert texts show", !!(await until(async () => !(await byName("Heating alert")) && (await byName("Heating over 12h in 24h")), 30_000)));
check("the hours sensor follows", !!(await until(async () => (await hoursTemp?.getMeasuredValueAttribute(true)) === 1400, 20_000)));
bridge.stdin.write(JSON.stringify({ alert: { enabled: false, on: false, texts: [], hours: 14 } }) + "\n");
check("the hours sensor stays with the guard off", !!(await until(() => statuses.findLast(s => s.devices === DEVICES + 1), 20_000)));
bridge.stdin.write(JSON.stringify({ alert: { enabled: false, on: false } }) + "\n");
check("turning the waste guard off removes the Heating alert", !!(await until(() => statuses.findLast(s => s.devices === DEVICES), 20_000)));

// Changes on the hub side reach the controller (held values settle after 20 s).
domain.Room[0].CalculatedTemperature = 230;
const seen = await until(async () => (await tUpper.getLocalTemperatureAttribute(true)) === 2300, 40_000);
check("temperature change on the hub reaches the controller", !!seen);
domain.RoomStat[0].MeasuredHumidity = 64;
check("humidity change on the hub reaches the controller", !!(await until(async () => (await humidity()) === 6400, 30_000)), `${await humidity()}`);
domain.HeatingChannel[0].HeatingRelayState = "On";
check("a heating relay turning on opens Boiler on", !!(await until(async () => (await boilerClosed()) === false, 30_000)));
domain.HeatingChannel[0].HeatingRelayState = "Off";
check("and it closes again when the relay turns off", !!(await until(async () => (await boilerClosed()) === true, 30_000)));
Object.assign(domain.Room[1], { PercentageDemand: 0, ControlOutputState: "Off" });
check(
    "a room that stops drawing heat goes idle",
    !!(await until(async () => (await tGround.getThermostatRunningStateAttribute(true))?.heat === false, 30_000)),
);

// A room first seen after the bridge is online (the hub was unreachable at startup, or the room is new) shows its
// temperature too: matter.js only links a measured temperature to thermostats present when the node goes online.
domain.Room.push({ id: 3, Name: "Study", CalculatedTemperature: 176, CurrentSetPoint: 190 });
const study = await until(() => byName("Study"), 60_000);
const tStudy = study?.getClusterClient(Thermostat.Cluster);
const studyTemp = () => tStudy?.getLocalTemperatureAttribute(true).catch(() => undefined);
check("a room added while online shows its temperature", !!(await until(async () => (await studyTemp()) === 1760, 30_000)), `${await studyTemp()}`);
domain.Room[2].CalculatedTemperature = 181;
check("and follows the hub's changes", !!(await until(async () => (await studyTemp()) === 1810, 30_000)), `${await studyTemp()}`);
domain.Room.pop();
check("the added room goes away again", !!(await until(() => statuses.findLast(s => s.devices === DEVICES), 30_000)));

// A restart (reboot, upgrade) must keep the pairing.
let code = await stopBridge(bridge);
check("bridge stops cleanly", code === 0, `exit ${code}`);
check("no storage left unclosed", !bridgeLog.includes("was not closed"));
const before = statuses.length;
bridge = startBridge();
bridge.stdin.write(JSON.stringify({ url: `http://127.0.0.1:${PORT}`, secret: SECRET }) + "\n");
// This time the guard is on: its sensor must be there before the bridge goes online.
bridge.stdin.write(JSON.stringify({ alert: { enabled: true, on: false } }) + "\n");
const again = await until(() => statuses.slice(before).find(s => s.devices >= DEVICES), 60_000);
check("after a restart the Heating alert is there from the start", again?.devices === DEVICES + 1, `${again?.devices} devices`);
check("after a restart the bridge is still paired", again?.commissioned === true && again?.fabrics?.length === 1);
domain.Room[1].CalculatedTemperature = 185;
const reconnected = await until(async () => {
    try {
        return (await tGround.getLocalTemperatureAttribute(true)) === 1850;
    } catch {
        return false;
    }
}, 90_000);
check("controller reconnects after the restart without re-pairing", !!reconnected);
patches.length = 0;
await hwOnOff.on();
p = await until(() => patches.find(x => x.path === "/data/domain/HotWater/2"));
check("commands work after the restart", p?.data.RequestOverride.SetPoint === 1100);
// The bridge announced its shutdown, so the controller drops the old subscription within half a minute and
// subscribes again (patches/@matter+node: without it, it waits out the subscription timeout, minutes).
check("the controller sees the Heating alert soon after the restart", !!(await until(() => byName("Heating alert"), 60_000)));

// Unpairing
await node.decommission();
const unpaired = await until(() => statuses.findLast(s => s.commissioned === false && statuses.indexOf(s) > statuses.indexOf(paired)), 15_000);
check("removing the bridge from the controller is reported", !!unpaired);

// Shutdown: closing stdin stops the bridge.
await controller.close();
code = await stopBridge(bridge);
check("bridge exits when the dashboard goes away", code === 0, `exit ${code}`);

mock.close();
rmSync(storage, { recursive: true, force: true });
if (failures) console.log("\n--- controller log ---\n" + controllerLog.join("\n") + "\n--- bridge log ---\n" + bridgeLog.split("\n").slice(-40).join("\n"));
console.log(failures ? `\n${failures} FAILED` : "\nALL PASSED");
process.exit(failures ? 1 : 0);
