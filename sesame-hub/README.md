# sesame-hub

**The server side of a [sesame](https://github.com/delahn/sesame) fleet.** It owns the address plan, issues per-machine credentials and terminates the WireGuard tunnel.

Two programs, one interface between them:

```
   sesame-hub (NAS, always on)                    sesame (each machine)
   ───────────────────────────                    ─────────────────────
   init            → hub.json                     up --config pc1.sesame
   peer add        → pc1.sesame   ─── copy ───▶   · decrypts with a passphrase
   serve           → WireGuard                    · brings the tunnel up
                                                  · enables SSH for the operator key
```

The bundle **is** the interface: it carries the client's WireGuard key, its fixed address, the hub's public key and endpoint, and the SSH keys that may log in. Nothing else is exchanged, no API is called at runtime, no inbound port is opened on the client.

## Router provides the tunnel (FRITZ!Box)

If the tunnel terminates on the router instead of the hub, you export one WireGuard configuration per device from the FRITZ!Box and hand it to `sesame-hub`:

```bash
SESAME_SEAL_PASSPHRASE='…' sesame-hub import --wg buero-pc.conf --name buero-pc --role windows
```

That produces two artefacts:

| File | Goes to | Contains |
|---|---|---|
| `buero-pc.sesame` | the machine | the router's WireGuard config, sealed, plus the SSH key that may log in |
| `buero-pc_ed25519` | you | the generated private SSH key — **this is the login for that machine** |

`buero-pc_ed25519.pub` sits next to it; the bundle already carries it. If a `hub.json` exists, the peer is registered there with the router-assigned address, so the inventory stays complete even when the hub does not terminate the tunnel.

On the machine both routes work:

```bash
sesame up --config buero-pc.sesame                    # one file, sealed
sesame up --wg buero-pc.conf --ssh-key buero-pc_ed25519.pub   # two files, plain
```

The second form needs no sealing at all — useful when the box is on a workbench and you just want the tunnel plus your login.

## Quickstart

On the hub (Linux, root, one NIC):

```bash
sesame-hub init --name office \
  --endpoint vpn.example.com:51820 \
  --subnet 10.88.0.0/24 \
  --ssh-key "ssh-ed25519 AAAA… operator@hub"

sesame-hub serve            # needs root + a TUN device
```

For every machine:

```bash
SESAME_SEAL_PASSPHRASE='a long passphrase' \
  sesame-hub peer add --name buero-pc --role windows
# → buero-pc.sesame, and the peer is registered in hub.json
```

Copy `buero-pc.sesame` to the machine and run:

```bash
SESAME_PASSPHRASE='a long passphrase' sesame up --config buero-pc.sesame --json
```

`sesame up --dry-run` shows the plan without touching the system — useful for finding out what a bundle will do before running it as an administrator.

## Commands

| Command | Purpose |
|---|---|
| `init` | create the hub: keypair, address plan, listen port, endpoint, operator SSH keys |
| `peer add` | allocate the next free address, generate the client keypair, seal the bundle, register the peer |
| `peer list` | who exists, which address, active or revoked (`--json`) |
| `peer revoke` | mark a peer revoked — its key stops being accepted on the next `serve` |
| `serve` | bring the tunnel up with the embedded WireGuard (wireguard-go) |
| `wgconf` | print a `wg-quick` compatible config instead, for hubs that prefer the OS service |
| `status` | hub summary (`--json`) |

Exit codes: `0` ok · `2` usage/config · `3` privileges · `4` WireGuard.

## Address plan

`init` sets the hub to the first usable address of the subnet (`.1`) and reserves `.2–.9` for infrastructure. `peer add` hands out `.10` upward, skipping anything taken, so a machine keeps its address across reinstalls as long as its peer entry exists.

```
10.88.0.1     hub
10.88.0.2-9   infrastructure (NAS, router, jump hosts)
10.88.0.10+   machines
```

## The bundle

A `*.sesame` file is sealed with Argon2id (64 MiB, t=3) + XChaCha20-Poly1305, with the KDF header authenticated as AAD — the same format `sesame` writes and reads. Inside is exactly the config `sesame up` consumes:

```json
{
  "version": 1,
  "name": "buero-pc",
  "wireguard": {
    "private_key": "…",
    "address": ["10.88.0.10/32"],
    "peers": [{ "public_key": "<hub>", "endpoint": "vpn.example.com:51820",
                "allowed_ips": ["10.88.0.0/24"], "persistent_keepalive": 25 }]
  },
  "ssh": { "enable": true, "port": 22, "authorized_keys": ["ssh-ed25519 AAAA… operator@hub"] },
  "agent": { "name": "buero-pc" }
}
```

Whoever holds the bundle and the passphrase can join the fleet. That is deliberate: no accounts, no tokens to leak on the hub, and revoking a machine is one command plus a hub restart.

## Security notes

- `hub.json` contains the hub's private key — `chmod 600`, never in git, back it up separately.
- Bundles are sealed; the passphrase travels separately (out of band), never next to the file.
- `peer revoke` only marks the peer. The running hub keeps the session until it is restarted — that is the point of a stateless server: restart to apply.
- Give each machine its own bundle. A shared bundle means a shared identity and no way to revoke one host.
- SSH access is granted through `ssh_authorized_keys` in the bundle; the operator key is the same for all machines, but each machine can extend its own `authorized_keys` afterwards.

## What is verified

Built and driven on Linux (amd64):

- `init` → `hub.json` with hub keypair, `/24` plan, operator keys
- `peer add` → bundle written, address allocated (`.10`, `.11`), peer registered
- the emitted bundle decrypts in **sesame 0.3.0** and `sesame up --config … --dry-run` returns `ok: true` with the expected address, peer and SSH state — the contract between the two programs is exercised, not assumed
- `peer list`, `peer revoke`, `status --json`

Not yet exercised: `serve` with a real TUN device and a live handshake (this development container has no `/dev/net/tun`), and the `wgconf` output against a real `wg-quick` run.

## License

MIT. Embeds no third-party binaries; links `wireguard-go` (MIT) and `golang.org/x/crypto` (BSD-3-Clause).
