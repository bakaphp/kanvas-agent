# kanvas-agent

A small program you install on a machine (a Linux VM, a Mac mini, later Windows) so
[Kanvas](https://github.com/bakaphp/kanvas-ecosystem-api) can control it: send it work, get the results
back as they happen, and manage it remotely. Kanvas's agents use it to write code, run builds, use a
browser or a desktop app on a real machine, with no person at the keyboard.

> **Status:** design approved for a first version, no code yet.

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
| Isolation | Docker / Podman | microVMs, OpenShell |

- Kanvas never talks to a worker directly, only to kanvas-agent. Workers listen on localhost only.
- Each worker has one adapter here that turns it into the same commands and events.
- The agent tells Kanvas which workers are installed; Kanvas picks by what a machine can do, not by name.
- Approvals always go through Kanvas, whatever the worker's own approval screen is.
- Model keys and GitHub tokens come from Kanvas for each task and are not kept on the machine.

Swapping a worker means a new adapter in this repo. Kanvas and the enrolled machines don't change.

## Enrolling a machine

A machine is always tied to a company. An admin enrolls it once:

```bash
kanvas-agent enroll --kanvas https://<kanvas api> --app-key <app key> --company <company uuid>
# paste the admin's Kanvas token when asked
```

1. The admin's Kanvas token is read from the terminal, checked by Kanvas, and never saved.
2. Kanvas checks the user is an admin of that company, registers the machine under it, and returns a
   **machine credential**.
3. The agent saves only the Kanvas URL, app key, machine id and machine credential (readable by its own
   user only). Every later call uses that credential.
4. Revoking the machine in Kanvas cuts it off. Moving it to another company means enrolling it again.

Then install it as a service (systemd on Linux, launchd on macOS):

```bash
kanvas-agent install
```

## Talking to Kanvas

| Direction | How |
|---|---|
| Kanvas → machine | A small "you have work" signal, then the machine fetches the command over HTTPS |
| Machine → Kanvas | Command results and a live stream of events (what the agent is doing, questions, permission requests) over HTTPS |
| Keep-alive | `hello` on connect (version, OS, installed workers), a heartbeat every 30 s |
| After a disconnect | Running work keeps going; the machine catches up on missed commands and resends events when it reconnects |

Commands (first set): `ensure_runtime`, `stop_runtime`, `http` (passed to the local coding agent),
`subscribe_events`, `prepare_worktree`, `push`, `exec`, `housekeep`, `update`.

## Where it runs

| Machine | Use for |
|---|---|
| Linux VM (any cloud or your own server) | The default: backend and web work, Android builds, browser work, Linux desktop apps |
| Mac mini or a rented cloud Mac | iOS and macOS apps (Xcode, Simulator), Mac-only apps |
| Windows VM | Windows-only desktop apps (later) |

## Roadmap

1. **v0, Linux + opencode.** Enroll, connect, heartbeat, run opencode sessions for Kanvas tasks, push a
   branch. No SSH after install.
2. **Live control.** Live events instead of polling, run commands, restart and clean up from Kanvas.
3. **macOS.** Mac mini support, one macOS user per company.
4. **Pull request loop.** CI and review feedback flow back into the session; Sentry issues can start a
   fix; cost per task.
5. **More workers.** Claude Code and Codex, a second model that reviews the diff, desktop work.
6. **Windows, signed self-updates.**

## Building

Go 1.25+, standard library first. One static binary per platform (`darwin-arm64`, `linux-amd64`,
`linux-arm64`, later `windows-amd64`).

```bash
go build ./cmd/kanvas-agent
go test ./...
```

## License

To be decided.
