# sesame

**One binary that opens a sealed config, brings up a WireGuard tunnel and makes SSH reachable — so an agent can get onto a machine without anyone shipping it plaintext credentials or installing WireGuard first.**

Built for handing a machine to a remote agent (Hermes, Claude Code, Codex, a cron script, an MCP server — anything that can run a command). No WireGuard installation, no OpenSSH configuration, no separate installer: one file per platform.

```
sesame keygen            create a WireGuard keypair + an SSH identity
sesame template          print a documented example config
sesame seal --in …       encrypt that config with a passphrase
sesame up --config …     decrypt, bring the tunnel up, enable SSH access
sesame status --json     machine-readable state for the calling agent
sesame ui --app          local UI in its own window (Edge/Chrome app mode)
sesame doctor            what this machine can and cannot do
```

## Why

Giving a remote agent access usually means one of these: a WireGuard config lying around in plaintext, an SSH key in a repo, a VPN client installed by hand, or an RDP port opened to the internet. All of them are easy to get wrong and hard to revoke.

`sesame` collapses that into a single artefact — an encrypted file plus one executable:

- **sealed at rest** — Argon2id (64 MiB, t=3) + XChaCha20-Poly1305. The file is useless without the passphrase, and tampering with the KDF header breaks decryption instead of weakening it.
- **nothing to install** — WireGuard is embedded (wireguard-go; `wintun.dll` is compiled into the Windows binary and extracted on first use).
- **agent-friendly** — every command has `--json`, a documented exit code, and writes a status file. No screen-scraping, no parsing human prose.
- **revocable** — the tunnel only exists while a peer accepts the public key. Rotate the keypair, re-seal, done.

## Install

Download the binary for your platform from the [releases](../../releases), put it somewhere on `PATH`, done. Or build it yourself:

```bash
go build -trimpath -ldflags "-s -w" -o sesame .
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o sesame.exe .   # Windows
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -o sesame-macos .
```

## Quickstart

## Two ways in

**One file** — a sealed bundle issued by [`sesame-hub`](https://github.com/delahn/sesame-hub), containing keys, address, peer and SSH access:

```bash
sesame up --config pc1.sesame --json
```

**Two files** — a plain WireGuard config straight from the router (a FRITZ!Box exports exactly this format) plus an SSH key:

```bash
sesame up --wg fritzbox-buero.conf --ssh-key buero_ed25519.pub --json
```

`--ssh-key` accepts a public key or a private one (the public part is derived with `ssh-keygen -y`). Without it the tunnel still comes up, only SSH stays off. Neither file is written anywhere; the config is read, applied and forgotten.

**From scratch**, when you have neither:

```bash
# 1. keys for this machine
sesame keygen --out ./keys
#    → keys/wg_private.key, keys/wg_public.key, keys/id_ed25519(.pub)

# 2. hand the WireGuard public key to whoever runs the hub
cat keys/wg_public.key

# 3. describe the connection
sesame template > config.json      # then edit: private_key, peers, authorized_keys

# 4. seal it
SESAME_SEAL_PASSPHRASE='a long passphrase' sesame seal --in config.json --out machine.sesame

# 5. on the target machine, as root/Administrator
SESAME_PASSPHRASE='a long passphrase' sesame up --config machine.sesame --json
```

`sesame up` stays in the foreground and keeps the interface alive until it is interrupted. To run it unattended, put it in a service: a `schtasks` task, a `systemd` unit or an `launchd` plist (see [Running it unattended](#running-it-unattended)).

Before touching anything, ask it what it would do:

```bash
sesame up --config machine.sesame --dry-run --json
```

## Configuration

`sesame template` prints this with placeholders; any JSON editor works.

```jsonc
{
  "version": 1,
  "name": "workshop-pc",
  "wireguard": {
    "private_key": "<base64, from sesame keygen>",
    "address": ["10.88.0.7/32"],        // addresses for this machine
    "mtu": 1420,
    "dns": [],                          // reported, applied by you (see below)
    "peers": [
      {
        "public_key": "<base64 public key of the hub>",
        "preshared_key": "<optional 2nd factor>",
        "endpoint": "hub.example.com:51820",
        "allowed_ips": ["10.88.0.0/24"], // keep this narrow
        "persistent_keepalive": 25
      }
    ]
  },
  "ssh": {
    "enable": true,
    "user": "",                         // empty = the user running sesame
    "port": 22,
    "authorized_keys": ["ssh-ed25519 AAAA… agent@hub"]
  },
  "agent": {
    "name": "workshop-pc",
    "status_path": "/var/lib/sesame/status.json",
    "interface": ""                     // empty = sesame0 / Sesame / utun
  }
}
```

| Field | Meaning |
|---|---|
| `wireguard.address` | CIDR addresses assigned to the tunnel interface |
| `wireguard.peers[].allowed_ips` | what is routed through the tunnel — **keep it narrow** |
| `wireguard.dns` | reported only; wire it into your resolver if you need it |
| `ssh.authorized_keys` | public keys appended to `authorized_keys` (Windows: `administrators_authorized_keys`) |
| `agent.status_path` | where the JSON status file is written (default: nowhere) |

## Web UI

```bash
sudo sesame ui --app      # own window, no tabs, no address bar
sudo sesame ui            # or as a normal browser tab
```

It prints a URL with a one-time token and opens the browser:

![sesame ui](docs/ui.png)

The interface binds to **loopback only** and every API call needs the token from that URL — a page on
another origin cannot drive it, and another user on the machine cannot reach it without reading your
terminal. What it gives you:

- live tunnel state (interface, addresses, peers, public key, uptime, last error)
- pick a sealed file from the working directory, enter the passphrase, **start** or **stop** the tunnel
- open a sealed config into a form, edit it, seal it again under a new name
- generate a fresh WireGuard keypair and copy the public key for the hub
- the process log

Start/stop changes system state, so the UI must run elevated — same rule as `up`; without it the button
returns the error instead of a half-configured interface. The passphrase lives only in the browser tab
and the process memory, never in a file or a log.

The same operations are available over the JSON API if you would rather script them:
`GET /api/state`, `POST /api/unseal`, `POST /api/seal`, `POST /api/up`, `POST /api/down`,
`POST /api/keygen` — header `X-Sesame-Token: <token>`.



## Setup on a new machine

Two commands answer "what is missing here, and what of it can sesame install itself":

```bash
sesame capabilities          # cpu, ram, disk, gpus, tools, roles
sesame install               # checklist: ok / missing / manual, with a command or an installer
sesame install --apply ssh   # do the safe part
```

`capabilities` is also the input for routing: `roles` (gpu, gpu-large, comfyui, blender) is what a
scheduler matches a job against, so a machine only receives work it can actually run.

In the UI the same list appears as **Setup & capabilities**, one row per requirement:

- green **ok** — nothing to do
- red **Install** — sesame can do it itself (SSH server, autostart of the tunnel)
- amber **Copy command** — the tool is large or licensed, so sesame prints the exact command instead of
  installing silently. ComfyUI and Blender are deliberately in this group: a button that silently pulls
  50 GB of models is not a button, it is a trap.

`sesame install --apply autostart --config bundle.sesame` registers the tunnel as a service — a scheduled
task on Windows (at logon, restart on failure), a systemd unit on Linux, a launchd agent on macOS.

## The agent contract

This is the part that makes the tool usable by something other than a human.

**Exit codes**

| Code | Meaning |
|---|---|
| `0` | success (with `--dry-run`: plan printed, nothing changed) |
| `2` | usage error, unreadable/invalid config, wrong passphrase |
| `3` | not elevated — rerun as root/Administrator |
| `4` | WireGuard failed (TUN device, driver, device config) |
| `5` | SSH setup failed |

**Status JSON** — written to `agent.status_path` and to stdout with `--json`:

```json
{
  "ok": true,
  "version": "0.1.0",
  "agent": "workshop-pc",
  "os": "windows",
  "interface": "Sesame",
  "wireguard": "up",
  "ssh": "running on port 22",
  "addresses": ["10.88.0.7/32"],
  "peers": 1,
  "public_key": "…",
  "since": "2026-12-05T16:01:53Z"
}
```

`wireguard` is one of `up`, `planned`, `failed`, `partial`, `closed`; `error` carries the reason.

**Passphrase** — `--passphrase-file FILE`, or `$SESAME_PASSPHRASE` (`$SESAME_SEAL_PASSPHRASE` when sealing), or an interactive prompt. Environment first, so a supervisor can hand it over without a TTY.

**Two-line integration**

```bash
sesame up --config /etc/sesame/host.sesame --json && ssh -o StrictHostKeyChecking=no agent@10.88.0.7
```

```powershell
.\sesame.exe up --config .\host.sesame --json
if ($LASTEXITCODE -eq 0) { ssh agent@10.88.0.7 }
```

For MCP servers and agent frameworks that spawn commands, expose `sesame status --json` and `sesame up --dry-run --json` as read-only tools and keep `up` behind an approval step — it changes system state.

## Running it unattended

There is deliberately no `install` subcommand in 0.1.0 — service managers differ enough that a generated unit is usually worse than a five-line one you wrote yourself.

**Windows** (runs at logon, no console window):

```powershell
$action = New-ScheduledTaskAction -Execute 'C:\Tools\sesame.exe' `
  -Argument 'up --config C:\Tools\host.sesame --json'
$trigger = New-ScheduledTaskTrigger -AtLogOn
$set = New-ScheduledTaskSettingsSet -Hidden -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
Register-ScheduledTask -TaskName 'sesame' -Action $action -Trigger $trigger -Settings $set -RunLevel Highest
```

The passphrase then lives in the task's environment or a DPAPI-protected file — `--passphrase-file` pointing at a file readable only by that account is the simplest honest setup.

**Linux** (`/etc/systemd/system/sesame.service`):

```ini
[Unit]
Description=sesame tunnel
After=network-online.target

[Service]
ExecStart=/usr/local/bin/sesame up --config /etc/sesame/host.sesame --json
EnvironmentFile=/etc/sesame/env        # SESAME_PASSPHRASE=…
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

## Security notes

What the seal protects: the file at rest, in transit (email, USB stick, git — don't, but it survives it) and on a backup. WireGuard's own traffic is encrypted independently; the seal protects the *keys in the config*, which is what actually matters.

What it does not protect: a machine where someone is already root and can read the running process or the passphrase file. If an attacker has that, they have the tunnel anyway.

Operational hygiene:

- `chmod 600` on the sealed file and the passphrase file (`sesame` writes 0600 on the sealed output).
- Keep `allowed_ips` as narrow as the job allows — `0.0.0.0/0` turns the target into a full-tunnel client.
- One keypair per machine. Revoke by removing the public key from the hub; the sealed file becomes inert.
- The Argon2id parameters are stored in the file header, so raising them later still decrypts old files.

## What 0.2.0 actually does

Verified on Windows 11 (amd64) and Linux (amd64):

- `keygen`, `template`, `seal`, `open` — round-trip tested, wrong passphrase rejected, UTF-8 BOM in the source JSON handled.
- `ui` on Linux: state, unseal (with a wrong passphrase rejected), seal, and the root check answered
  correctly over the API; the browser page lists sealed files, loads a config into the editor and seals
  it back to disk.
- `up` on Windows: embedded `wintun.dll` extracted, WireGuard adapter created (`WireGuard Tunnel`, state `Up`), `10.99.0.9/32` assigned, status `ok:true`, adapter removed again on exit.
- `up --dry-run` and the privilege check (`exit 3`) on both platforms.

Not exercised end-to-end yet: a live handshake against a real hub, DNS wiring, macOS. Address and route configuration shells out to `ip`, `netsh`, `ifconfig`/`route` — the same approach `wg-quick` takes.

## License

MIT for the code. The Windows binary embeds `wintun.dll` (WireGuard LLC, redistributable prebuilt driver, see [wintun.net](https://www.wintun.net)) and links `wireguard-go` (MIT).
