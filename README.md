# hospitium-agent

A small Go agent for Raspberry Pi that keeps Google TVs at the configuration Hospitium asks for, over ADB. Licensed Apache-2.0.

**The agent's only job is managing TVs.** It doesn't serve the guest interface, handle reservations or talk to Home Assistant. TVs work normally without it. The same binary also carries a separate [access service](#access-service-simulated-only) for door codes and climate, which runs as its own process and shares nothing with the TV agent but plumbing.

It runs in one of two modes:

- **Standalone:** desired state comes from a JSON file you edit (`--local`). No account, no control plane, no network beyond the TVs. See [`examples/desired.json`](examples/desired.json).
- **Managed:** desired state and one-time operations (such as clearing streaming sign-ins between guests) come from a control plane that speaks [`hospitium-protocol`](https://github.com/spectrum-labs-tech/hospitium-protocol).

## How it works

Every 30–60 seconds, with jitter, the agent:

1. **Pulls** desired state from the control plane over HTTPS (`GET /v1/agent/desired-state`). Nothing connects *in* to the property.
2. **Reconciles** each assigned TV over ADB:
   - **Observe:** reads installed package versions, the HOME activity and settings.
   - **Diff:** compares those against the desired state.
   - **Apply** only what differs: install or upgrade the launcher (after verifying its SHA-256), activate it, and apply allowlisted settings.
   - **Verify** the result.

   A compliant TV only receives read-only commands.
3. **Executes one-time operations** such as clearing streaming-app data at checkout, rebooting, or running diagnostics. Each operation has a durable execution record, so a finished operation is never repeated because a report was lost or the agent restarted. Expired operations are refused.
4. **Reports** device health, versions, conditions and operation results.

Each report also carries the TV's facts (model, build fingerprint, where HOME resolves) and
**capability observations**: only what the agent saw happen on that TV, never what a model is
expected to do. Examples: activation took effect or was ignored, an install verified, an app's data
cleared and verified (one result per package), HOME still resolved to the launcher after a reboot.
A refused command is reported as unsupported; an unreachable TV proves nothing either way.
Observations from the simulator are labeled `simulated`, never `verified`.

When the control plane is unreachable, the agent keeps reconciling from its cached desired state, but it never runs one-time operations from the cache. Failing TVs back off exponentially (15s up to 10 minutes) without blocking the other TVs.

The agent has no arbitrary shell feature. Its `tv.Device` interface is a closed list of actions.

## Install

On a Raspberry Pi (any generation) or any 64-bit Linux box with systemd, as root:

```bash
curl -fsSL https://github.com/spectrum-labs-tech/hospitium-agent/releases/latest/download/install.sh   | sudo sh -s -- --server https://hospitium.example.com --token hse_...
```

The control plane shows this line, with a single-use token filled in, when you add a hub with
"Use my own hardware". The script picks the build for the machine (`armv6`, `armv7`, `arm64`,
`amd64`), checks its SHA-256 against the release's `checksums.txt`, installs `adb` (with apt), the
binary and the systemd unit, enrolls the hub and starts it.

- **Without `--token`** it installs only. A new hub then waits to be claimed by its code, which the
  script prints.
- **To update**, run it again with no arguments. The hub keeps its enrollment.
- `--version vX.Y.Z` installs a particular release.

To do it by hand instead: download `hospitium-agent_<version>_linux_<arch>.tar.gz` and
`checksums.txt` from the release, check the archive with `sha256sum -c`, install the binary to
`/usr/local/bin/` and `hospitium-agent.service` to `/etc/systemd/system/`, and create a system user
named `hospitium`.

## Standalone mode

```bash
sudo install -m 0644 examples/desired.json /var/lib/hospitium-agent/desired.json   # then edit it
sudo -u hospitium HOSPITIUM_AGENT_STATE_DIR=/var/lib/hospitium-agent   hospitium-agent run --local /var/lib/hospitium-agent/desired.json
```

To make systemd use it, add `--local /var/lib/hospitium-agent/desired.json` to `ExecStart` in the unit. A TV that hasn't approved the hub is asked once and then left alone, so nobody watching it gets the prompt again; to have the hub ask again while you're at the TV, give that device an `"authorize_until"` time a few minutes ahead in `desired.json`. Observed state is written to `status.json` in the state directory after every pass. Bump a device's `generation` when you change its spec, so `status.json` shows when the TV has caught up. One-time operations need a control plane.

## Managed mode: claim the hub by its code

1. Print the hub's claim code for its label: `sudo -u hospitium HOSPITIUM_AGENT_STATE_DIR=/var/lib/hospitium-agent hospitium-agent claim-code`. Put the label inside the case or on the packaging: anyone who sees the code could claim the hub before you.
2. Tell the hub where its control plane is: `sudo mkdir -p /etc/hospitium-agent && echo HOSPITIUM_SERVER=https://hospitium.example.com | sudo tee /etc/hospitium-agent/agent.env`, then `sudo systemctl enable --now hospitium-agent`. Until it's claimed, the hub checks in every 30 seconds or so and logs its code.
3. In the control plane, add the hub by its code and choose the property. The hub picks up its credential on its next check and carries on as a managed hub.

Once claimed, the hub looks for TVs on its network every 5 minutes (mDNS: Cast and Android wireless debugging adverts) and reports them, so the control plane can offer them to you to add, without typing IP addresses. Nothing is managed until you add it. The TVs must be on the same network segment as the hub for it to see them. Speakers and other Cast devices without a screen are left out, and a screen that only casts (an older Chromecast, a smart display) is reported as one the hub can't manage: only Android TV and Google TV devices, which run the TV remote service, have ADB.

When the hub is removed in the control plane, it stops managing its TVs, forgets its credential and goes back to waiting to be claimed, with the same code. Nothing needs doing on the hub.

To reset a hub by hand (if someone else claimed it first), stop the service and delete its state directory. It makes a new secret, and so a new code, and each TV has to approve it again.

## Managed mode: enroll with a token

For a hub without a label, an enrollment token works too.


1. In the control plane, create a controller for the property. The response includes a **single-use enrollment token**, valid for 24 hours.
2. On the Pi:
   ```bash
   sudo -u hospitium HOSPITIUM_AGENT_STATE_DIR=/var/lib/hospitium-agent \
     hospitium-agent enroll --server https://hospitium.example.com --token hse_...
   sudo systemctl enable --now hospitium-agent
   ```
3. On each TV, enable developer options and network debugging. See [docs/google-tv.md](docs/google-tv.md). If the option exists, turn on *Disable adb authorization timeout*.
4. In the control plane, register the TV with its ADB address (`10.0.50.21:5555`) and assign it to this controller.
5. The first time the agent connects, the TV asks **"Allow debugging?"**. Tick *Always allow* and accept with the remote. Until then the device reports `unauthorized` with that instruction.
6. Set the desired state (launcher version, activation strategy, cleanup apps) in the control plane. The agent converges within one poll interval.

**Network requirement:** TVs and the Pi must sit on a management or IoT network segment, and TCP 5555 to the TVs must be reachable only from the Pi, never from guest Wi-Fi. See [docs/google-tv.md](docs/google-tv.md) §5.

### Recovery

| Situation | Fix |
|---|---|
| Stock home screen needed back | Set `activation: none`. The agent re-enables the stock launcher. Manually: `adb shell pm enable com.google.android.apps.tv.launcherx` |
| Bad launcher release | **Roll forward**: publish the last good build again with a higher versionCode and set that as desired. The agent never downgrades or uninstalls, because both delete the launcher's data, including its pairing. If the desired version is lower than the installed one, the device reports non-compliant with an error saying so, and nothing on the TV changes |
| Pi replaced | Enroll the new Pi and reassign the TVs, then accept the ADB prompt on each TV (new key) |
| TV lost ADB access after an OTA update | Device shows `unreachable` or `unauthorized`. Re-enable network debugging and accept the prompt |

## Commands

```
hospitium-agent enroll --server URL --token TOKEN [--state-dir DIR]
hospitium-agent claim-code [--state-dir DIR]
hospitium-agent run [--server URL] [--local FILE] [--adb PATH] [--interval 45s] [--once] [--simulate] [--debug]
hospitium-agent check --tv HOST:PORT [--launcher-apk FILE] [--strategy auto] [--reboots N] [--clear PKG,PKG] [--out FILE] [--yes]
hospitium-agent access --server URL --ha-url WS_URL --ha-token-file FILE [--state-dir DIR] [--claim-secret-file FILE] [--debug]
hospitium-agent version
```

### Checking a TV before it goes into service

`check` runs the hardware test protocol against one TV and prints what it observed:

```bash
hospitium-agent check --tv 10.0.50.21:5555                          # read-only: connect, model, build
hospitium-agent check --tv 10.0.50.21:5555 --yes   --launcher-apk launcher.apk --reboots 5   --clear com.netflix.ninja,com.google.android.youtube.tv --out tv1.json
```

It installs and activates the launcher (`--strategy auto` tries `home_activity`, then
`disable_stock`), reboots the TV and checks that ADB returns without a prompt and that HOME stays on
the launcher, then clears each app and verifies the clear. Results use the protocol's capability
observations, labeled `verified` on real hardware and `simulated` with `--simulate`. The report ends
with the checks only a person can do, like pressing HOME from inside an app or confirming an app is
back at its sign-in screen.

Anything that changes the TV needs `--yes`. It reboots the TV and signs apps out, so **never run it
while a guest is staying**.

`--simulate` manages in-memory simulated TVs, which persist to `simulated-tvs.json` in the state dir, so you can develop and demo without hardware. Simulated behavior is modeled on documented Android behavior and **is not evidence of real-device behavior**.

## Access service (simulated only)

> **Nothing here has run against real hardware or a real Home Assistant.** Every behavior below
> is exercised only by unit tests against a simulator and a fake Home Assistant WebSocket server
> written for those tests. No lock, thermostat, mini split or Home Assistant installation has been
> driven by this code. Treat every statement in this section as `[sim]`.

`hospitium-agent access` is a second, separate process on the hub. It keeps door-lock codes and
heating and cooling in step with stays, by driving a local Home Assistant over its WebSocket API.
It has its own state directory (default `/var/lib/hospitium-access`, never the TV agent's), its
own credential, and never touches a TV; the TV agent never sees a stay.

```bash
hospitium-agent access --server https://hospitium.example.com \
  --ha-url ws://10.0.50.2:8123/api/websocket --ha-token-file /etc/hospitium-access/ha-token \
  --claim-secret-file /var/lib/hospitium-agent/claim-secret.json
```

- **Claiming:** with no credential it polls `/v1/access/claim` with the hub's claim secret (the
  one the TV agent made; it is only read) until the owner turns access on.
- **Every pass** it pulls the schedule (`/v1/access/schedule?have=N`), stores it (a lower version is
  refused), judges its clock, reconciles locks and climate, and posts a report. With the control
  plane unreachable it carries on from the stored schedule.
- **Codes** go on a lock only from the stay's access start until its access end, never earlier and
  never removed earlier. Every store or clear is verified: send, wait, refresh the slot from the
  lock, read it back, compare. One command at a time per lock. It owns only the emergency and stay
  slots the schedule names, removes anything in them it can't account for, and never reads,
  changes or reports any other slot. A lock serving several units takes its emergency codes from
  the first unit in its list.
- **Clock:** trusted when synchronized since boot, or with a hardware clock whose time is not
  behind the last time it recorded nor the schedule's server time. Untrusted, it adds nothing,
  removes nothing, and holds climate where it is inside the hard limits.
- **Climate:** the unit's mode on every device in it, never opposing modes on one outdoor unit,
  setback when vacant, back to the occupied target before the next check-in, guests kept to their
  range, hard limits always.
- **Removed hub** (HTTP 410): it removes every code it owns from every lock (retrying a lock it
  can't reach, for ever), forgets its credential and schedule, and waits to be claimed again.

The Home Assistant token is read from a file and never logged. Home Assistant needs a user able
to write lock codes, which recent versions limit to administrators.

## State directory

| File | Purpose |
|---|---|
| `credentials.json` | control-plane URL and agent token (mode 0600; managed mode) |
| `status.json` | observed state of every TV (standalone mode) |
| `operations.json` | durable operation log used to deduplicate operations |
| `desired-state.json` | last desired state, used when the control plane is offline |
| `artifacts/` | SHA-256-verified APK cache |
| `.android/adbkey` | the agent's ADB identity. **Keep it**: losing it means every TV prompts again |

## Development

```bash
task check    # fmt, vet, lint (incl. context checks), tests, tidy, SPDX headers
task build:pi # static ARMv6 binary for every Raspberry Pi
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

**Releases** are cut with `task release BUMP=patch|minor|major`, never by tagging by hand. The task
tags the tip of `origin/main`, never a local commit. It does so only after CI has passed on that
exact commit and the commit builds from published modules alone (no `replace`, no untagged protocol
version). The tag publishes the binaries. `DRY_RUN=1` runs every check without tagging.

The tests cover:

- idempotent reconciliation
- upgrades that keep app data, and refusing to downgrade (roll forward only)
- install failure with backoff
- TV reboot
- ADB unauthorized
- cleanup verification
- operation deduplication across restart
- expired and unknown operations
- retry on a higher attempt
- offline reconcile from cache
- artifact integrity and scoping of the agent token
- standalone mode

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
