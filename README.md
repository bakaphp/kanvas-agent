# kanvas-agent

A small program you install on a machine (a Linux VM, a Mac mini, later Windows) so
[Kanvas](https://github.com/bakaphp/kanvas-ecosystem-api) can control it: send it work, get the results
back as they happen, and manage it remotely. Kanvas's agents use it to write code, run builds, use a
browser or a desktop app on a real machine, with no person at the keyboard.

> **Status:** beta. Enrollment, hello/heartbeat, the Pusher doorbell, the first
> command set (`shell.exec`, `fs.read`, `fs.write`, `agent.ping`, `agent.capabilities`), local event
> subscriptions (`events.subscribe`, `events.unsubscribe`) and the service installer work.

## How it works

```
Kanvas (control plane: agents, events, tasks, approvals)
   ▲   │
   │   │  the machine connects out to Kanvas; nothing on the machine is opened to the internet
   │   ▼
kanvas-agent (this repo, one binary, runs as a system service)
   ├─ coding agent   opencode today; Claude Code, Codex later
   ├─ shell          commands Kanvas sends, from an allow-list
   ├─ browser        Playwright / browser MCP
   └─ desktop        screen, mouse and keyboard (NVIDIA NOCA controllers)
```

- **The machine dials out.** It connects to Kanvas over HTTPS; Kanvas never needs SSH or an open port
  to reach it.
- **Kanvas decides, the machine does.** Plans, approvals and the record of every task live in Kanvas.
  The machine only runs what it is told and reports back.
- **Every machine belongs to one company.** Work, files, logins and credentials never cross companies.

## The rule: the agent is fixed, the workers are swappable

kanvas-agent and the protocol between it and Kanvas are the stable part. Everything that does the actual
work is a **worker** behind it, and is expected to be replaced as better tools come out:

| Slot | First choice | Could be replaced by |
|---|---|---|
| Coding agent | [opencode](https://opencode.ai) | Claude Code, Codex (over ACP) |
| Browser | Playwright / Chrome DevTools MCP | a better browser MCP |
| Desktop | [NVIDIA NOCA](https://github.com/NVIDIA/NOCA) controllers | Opensky, OS automation, a vendor API |
| Terminal | a live shell session in the agent | NOCA terminal controller |
| Apple builds | `xcodebuild`, `xcrun simctl` | Fastlane, Tuist |
| Note taker | the company's note-taker app (e.g. Granola) | local recording + speech-to-text |
| Isolation | Docker / Podman | microVMs, OpenShell |

- Kanvas never talks to a worker directly, only to kanvas-agent. Workers listen on localhost only.
- Each worker has one adapter here that turns it into the same commands and events.
- The agent tells Kanvas which workers are installed; Kanvas picks by what a machine can do, not by name.
- Approvals always go through Kanvas, whatever the worker's own approval screen is.
- Model keys and GitHub tokens come from Kanvas for each task and are not kept on the machine. The one
  exception is a ChatGPT plan login (below): it is made on the machine, stays there, and Kanvas never sees it.

Swapping a worker means a new adapter in this repo. Kanvas and the enrolled machines don't change.

## Install (one command)

On a Mac or Linux machine, without building anything:

```bash
curl -fsSL https://raw.githubusercontent.com/bakaphp/kanvas-agent/main/scripts/install.sh | sh -s -- --app <app key>
```

It downloads the newest release for the machine, checks it against the release's `SHA256SUMS`, keeps it in
`~/.kanvas/bin`, and runs `kanvas-agent install` with the arguments given (below). macOS builds are signed with
a Developer ID and notarized, so the Screen Recording and Accessibility permissions survive updates.
`KANVAS_AGENT_VERSION=v0.3.1-beta` pins a release.

From a binary you already have:

```bash
kanvas-agent install --app <app key>                                   # asks Email: and Password:
kanvas-agent install --app <app key> --admin --location <branch uuid>  # asks Kanvas admin key:
```

`install` does everything, with no sudo and no Homebrew:

1. Enrolls the machine if it has no config yet (the same flow as `login`, or `enroll` with `--admin`).
2. Creates the workspace folder, `~/.kanvas` by default (`--workspace DIR` to change it; also accepted
   by `login` and `enroll`).
3. Says hello and downloads the runtimes Kanvas lists for this machine (node, opencode, ...) into the
   workspace. Each download is HTTPS only, capped at 1 GiB and checked against its sha256 before it is
   unpacked; a runtime already installed at the same version is skipped.
4. Installs and starts the background service (below).
5. Asks Kanvas whether the machine is ready and prints `Ready for coding.` or what is missing.

Running it again is safe: it keeps the existing enrollment and only downloads what changed. The service
also re-checks the runtimes in the background each time it connects.

## Enrolling a machine

A machine is always tied to a company. There are two ways to enroll it:

Both talk to `https://graphapi.kanvas.dev` by default. `--kanvas <url>` is only needed for a
self-hosted Kanvas. `--location` is the uuid of the company branch the machine belongs to.

**Log in with your Kanvas account** (any user, on their own computer):

```bash
kanvas-agent login --app <app key> [--location <branch uuid>] [--name <machine name>]
# Email: and Password: are asked in the terminal (or read line by line from stdin when piped)
```

The machine becomes your **personal machine** in your current company (or the company of the branch
you pass): only your tasks and agents run on it, unless a company admin shares it with the whole company.

**Admin key + branch** (scripts, fleets, a machine set up for someone else):

```bash
kanvas-agent enroll --app <app key> --location <branch uuid> [--name <machine name>]
# Kanvas admin key: is asked in the terminal (or read from stdin when piped)
```

The machine becomes a **company machine**: any of the company's agents can be given work on it.

The machine name defaults to the hostname. `--config <path>` changes where the credential is saved
(default `~/.kanvas-agent/config.json`).

Either way:

1. Your Kanvas token is used for that one call and never saved on the machine.
2. Kanvas registers the machine under the company and returns a **machine credential**.
3. The agent saves only the Kanvas URL, app key, machine id, machine name, workspace folder and machine
   credential (`~/.kanvas-agent/config.json`, mode 0600). Every later call uses that credential.
4. Revoking the machine in Kanvas cuts it off: the agent logs `machine token rejected; enroll this
   machine again` and exits. Moving it to another company means enrolling it again.

Then start it:

```bash
kanvas-agent run            # stays in the foreground, logs to stderr, Ctrl-C to stop
kanvas-agent status         # Kanvas URL, app key, machine uuid and name (never the credential)
kanvas-agent capabilities   # what the machine would report to Kanvas, as JSON
kanvas-agent desktop setup  # macOS: grant the desktop worker its permissions, prove a screenshot works
kanvas-agent coding login --agent <agent id>  # sign an agent in to the ChatGPT plan it codes on
kanvas-agent version
```

To keep it running, install it as a per-user service that starts at login and restarts if it exits:

```bash
kanvas-agent install [--config PATH]   # enrolls first when there is no config (see above)
kanvas-agent service-status            # service file, and launchd state/pid or systemd is-active
kanvas-agent uninstall                 # stops the service and removes its file
```

- **macOS:** a LaunchAgent at `~/Library/LaunchAgents/dev.kanvas.agent.plist`, logging to
  `~/Library/Logs/kanvas-agent.log`. Per-user on purpose: Xcode and the Simulator live in the user's
  GUI session, which a system daemon cannot reach.
- **Linux:** a systemd user unit at `~/.config/systemd/user/kanvas-agent.service` (logs:
  `journalctl --user -u kanvas-agent`). Run `loginctl enable-linger $USER` once to keep it running
  after you log out.
- **Windows:** not supported yet.

The service runs this binary by its absolute path, so install from where the binary will stay.

## What the machine reports to Kanvas

When it connects, and whenever something changes, the agent tells Kanvas what the machine has, so
Kanvas can pick the right machine for a task:

- **Machine:** OS, CPU, memory, free disk, GPU, busy or free
- **Xcode:** versions installed and which one is active
- **Simulators:** iOS / watchOS / visionOS runtimes and devices, booted or not
- **Android:** SDK and emulators
- **Browsers:** Chrome, Chromium, Safari, Firefox, Edge and versions
- **Terminal:** shells available
- **Dev tools:** git, Docker, Node, PHP, Go, Python, Java
- **Note taker:** installed, and whether its user allowed the agent to read it
- **Workers:** which ones are installed and running

Only names and versions are reported, never file contents, keys, browsing history or meeting notes.

## Talking to Kanvas

| Direction | How |
|---|---|
| Kanvas → machine | A small "you have work" signal, then the machine fetches the command over HTTPS |
| Machine → Kanvas | Each command's result over HTTPS |
| Keep-alive | `hello` on connect (version, OS, capabilities, installed runtimes), a heartbeat every 30 s |
| Streaming output | `shell.exec` with `"stream": true` posts its output in chunks as it runs; Kanvas answering 404 kills the command |
| Pushed events | `events.subscribe` reads a local Server-Sent Events stream and posts its events as they happen |
| After a disconnect | Pending commands wait in Kanvas until the machine fetches them again; Kanvas fails a command nobody picked up in time |

Commands today: `shell.exec`, `fs.read`, `fs.write`, `agent.ping`, `agent.capabilities`,
`events.subscribe`, `events.unsubscribe`, `desktop.request`. Kanvas drives its coding sessions (worktree, opencode under
launchd, push) with these.

### Event subscriptions

`events.subscribe` makes the agent follow a Server-Sent Events stream on the machine itself (opencode's
`GET /api/event`) and push its events to Kanvas, so Kanvas does not hold a worker reading it:

```json
{"subscription_id": "01J…", "url": "http://127.0.0.1:20000/api/event",
 "username": "opencode", "password": "…", "max_seconds": 10800}
```

- Only `http`/`https` on `127.0.0.1`, `::1` or `localhost`; anything else is refused. Redirects are not
  followed.
- The first connect is made before answering: a failure is the command's error, success is
  `{"subscribed": true}` and the stream continues in the background. The same id again is
  `{"subscribed": true, "already": true}`. At most 32 at once.
- Complete events only (comment-only ones dropped), batched every 300 ms or at 64 KiB, posted to
  `POST /v1/runner/subscriptions/{id}/events` as `{"chunk_base64": "…"}`. A 404 or 410 ends the
  subscription; a 5xx or network error is retried 3 times (1 s, 2 s, 4 s), then that batch is dropped.
- A dropped stream reconnects (1 s, 2 s, 5 s, then every 10 s); events in the gap are lost.
- It ends at `max_seconds` (default 10800, max 21600), on `events.unsubscribe`
  (`{"subscription_id": "…"}` → `{"stopped": true|false}`), or when the service stops.
- The password and event contents are never logged.

## Coding on a ChatGPT plan

An agent codes with an API key by default. To use a ChatGPT plan instead, sign the agent in on the machine it
codes on, as the user the service runs as:

```bash
kanvas-agent coding login --agent <agent id>
```

It runs opencode's own sign-in: open the link, sign in to ChatGPT and type the code. The login is kept in that
agent's folder, `{workspace}/agents/<agent id>/worktrees/.home`, so each agent has its own. The command ends with
the models opencode offers for the plan. In Kanvas, set `CODING_ACCOUNT` to `chatgpt` and `CODING_MODEL` to one of
them. Run the command again when Kanvas reports that the login no longer works.

## Desktop worker (NOCA)

On macOS the agent runs NVIDIA NOCA's computer controller, a local HTTPS service that takes screenshots
and clicks and types, and relays Kanvas's requests to it. Kanvas decides what to do; the agent only keeps
the controller running and passes requests through.

- Kanvas lists it in hello's `provision` list as `noca`; once installed, the agent starts
  `computer_controller` as its own child process, bound to **127.0.0.1 only**, with a self-signed TLS cert
  and a random bearer token kept in `{workspace}/noca/` (0700, files 0600, a new token on every start). Its
  output goes to `{workspace}/noca/controller.log` (started fresh each time, capped at 20 MB). If it exits
  it is restarted after 2 s, 5 s, 15 s, then every 30 s; it is stopped with the agent.
- `desktop.request` relays one call:
  `{"method": "GET|POST", "path": "/screenshot/", "query": {"display_id": "1"}, "body": {…}|null, "timeout_seconds": 45}`
  → `{"status": 200, "json": {…}|null, "body_base64": "…"|null, "content_type": "…"}`. Only paths under
  `/health/`, `/screenshot/`, `/accessibility/`, `/mouse/`, `/keyboard/`, `/actions`, `/artifacts/`; a
  NOCA error is still a result with its status, and the command fails only when the controller is not
  running or cannot be reached. Bodies and the token are never logged.
- Capabilities report a `desktop` worker and `"desktop": {"installed", "running", "ready", "components"}`
  from NOCA's `/health/ready`, which is how Kanvas tells you what is missing.

Two permissions, for **both** programs (kanvas-agent and NOCA's `computer_controller`), in System
Settings → Privacy & Security. macOS checks the controller's own identity too, so granting only the agent is
not enough:

- **Screen Recording** (NOCA's `visual_adapter`): screenshots
- **Accessibility** (NOCA's `input_backend`): clicks and typing

`kanvas-agent desktop setup` walks through it: it prints the two paths, opens both panes, waits until the
controller reports ready (showing each component as it changes), then takes one screenshot to prove capture
works. If that screenshot fails with NOCA's internal error, it names the app that does not answer
accessibility requests: NOCA v0.0.1 scans every app within the screenshot's deadline, so one app that hangs
(a web-content helper, in practice) makes every screenshot fail until it is quit.

The agent runs as `ProcessType Interactive`; launchd's default spawn type is refused by ScreenCaptureKit. An
unsigned or ad-hoc-signed build loses both permissions on every rebuild: remove it with − and add it again.
Screen Recording often applies only to processes started after it was granted; if `visual_adapter` stays
`unavailable`, restart the kanvas-agent service.

## Run it locally

Against a local Kanvas (`php artisan serve`, Docker, or any reachable API):

```bash
make build                                   # bin/kanvas-agent (this machine) + bin/kanvas-agent-{darwin-arm64,linux-amd64,linux-arm64}
go run ./cmd/kanvas-agent login --kanvas http://localhost:8000 --app <app key> \
    --config /tmp/kanvas-agent.json
go run ./cmd/kanvas-agent run --config /tmp/kanvas-agent.json
```

When Kanvas has no Pusher configured, `hello` returns `"pusher": null` and the agent polls
`GET /v1/runner/commands` every 2 seconds instead of waiting for the doorbell, so a local setup needs
nothing but the API. The agent also checks for commands on every heartbeat, in case a doorbell is missed.

What the agent logs per command is only its id, type, duration and whether it succeeded. Payloads and
output are never logged: scripts sent by Kanvas carry git tokens and passwords.

## Where it runs

| Machine | Use for |
|---|---|
| Linux VM (any cloud or your own server) | The default: backend and web work, Android builds, browser work, Linux desktop apps |
| Mac mini or a rented cloud Mac | iOS and macOS apps (Xcode, Simulator), Mac-only apps |
| Windows VM | Windows-only desktop apps (later) |

## Roadmap

1. **Beta (this release), macOS + opencode.** One-command install, enroll, heartbeat; Kanvas runs opencode
   sessions on the machine and pushes the branch. No SSH.
2. **Live events.** The agent relays the coding agent's events instead of Kanvas polling them.
3. **Linux runtimes.** Install what a Linux machine needs for coding sessions; one macOS user per company.
4. **Pull request loop.** CI and review feedback flow back into the session; Sentry issues can start a
   fix; cost per task.
5. **More workers.** Claude Code and Codex, a second model that reviews the diff, desktop work.
6. **Windows, signed self-updates.**

## Building

Go 1.25+, standard library first. One static binary per platform (`darwin-arm64`, `linux-amd64`,
`linux-arm64`, later `windows-amd64`).

```bash
make build   # bin/kanvas-agent (this machine), bin/kanvas-agent-darwin-arm64, -linux-amd64, -linux-arm64
make test    # go vet + go test
```

Dependencies beyond the standard library: `github.com/coder/websocket` (Pusher doorbell) and
`golang.org/x/term` (hidden password prompt).

## License

To be decided.

## Releasing

### Every release

Bump `Version` in `internal/agent/agent.go`, merge to `main`, then on the release Mac:

```bash
make publish        # make release + a GitHub prerelease v<version> with everything in dist/
```

`make release` alone builds `dist/` (signed and notarized macOS binaries, Linux binaries, `SHA256SUMS`) without
publishing; `NOTARIZE=0 make release` signs without notarizing.

### One-time setup on the release Mac

Never commit any of these files: this repository is public.

1. **Developer ID certificate.** Only the Account Holder of the Apple team (Prompt Mine AI LLC, `QT5P9B392U`) can
   create one. Make the signing request on the release Mac, so its private key never leaves it:
   ```bash
   mkdir -p ~/.kanvas-signing && chmod 700 ~/.kanvas-signing && cd ~/.kanvas-signing
   openssl genrsa -out developer-id.key 2048 && chmod 600 developer-id.key
   openssl req -new -key developer-id.key -out DeveloperID.certSigningRequest -subj "/CN=Kanvas Agent Developer ID/C=US"
   ```
   The Account Holder uploads `DeveloperID.certSigningRequest` at developer.apple.com → Certificates → **+** →
   **Developer ID Application** (G2 Sub-CA) and sends back the `.cer`.
2. **Install it** with its private key in the login keychain, plus Apple's G2 intermediate
   (https://www.apple.com/certificateauthority/DeveloperIDG2CA.cer) when the Mac has only the older one. Use
   Keychain Access, or `security import` on a `.p12` made from the key and the certificate. Check:
   ```bash
   security find-identity -v -p codesigning   # must list "Developer ID Application: Prompt Mine AI LLC (QT5P9B392U)"
   ```
3. **Notarization credentials.** An Admin can create them: App Store Connect → Users and Access → Integrations →
   **Team Keys** → **+**, access **Developer**. Download the `.p8` (Apple shows it once), note its Key ID and the
   Issuer ID, and store them in the keychain:
   ```bash
   xcrun notarytool store-credentials kanvas-notary --key AuthKey_XXXX.p8 --key-id <KEY_ID> --issuer <ISSUER_ID>
   ```
   Then keep the `.p8` somewhere safe, outside this repository.

