# fleet-mcp

The nixconfig fleet MCP server: a stateless JSON-RPC 2.0 (Streamable HTTP)
server hosted on **delphi** that answers fleet questions and runs the fleet's
own tasks.

Two edges, one binary:

- **tailnet** — `tailscale serve` mount on delphi (`https://delphi.cloudforest-kardashev.ts.net:8470/`),
  no token: a tailnet peer (100.64.0.0/10) is trusted by source address.
- **public** — `https://fleet.bountystash.com/` through a Cloudflare Tunnel,
  bearer token required (`Authorization: Bearer <token>`, `X-Fleet-Token`, or
  `?token=<token>` for clients whose URL field is the only input, e.g. Gemini's
  *Custom apps* connector).

The token is `FLEET_MCP_TOKEN` in the environment (the systemd unit reads it
from the sops secret `CLOUDFLARE`-style apikeys plane: `FLEET.MCP.TOKEN`).
`FLEET_MCP_TAILNET_ALLOW=0` disables the tailnet bypass.

## Tools

| tool | what it does |
| --- | --- |
| `fleet_hosts` | inventory.toml: hosts, role, status, kind, arch, managed, network + live tailnet state (tailnet_matched, online, tailnet_ip, tailnet_peer, path); filters status/kind/managed/query |
| `fleet_host` | one host: full inventory record + its tailnet peer (online, last seen, addresses, tags, path) |
| `tailnet_status` | the tailnet as delphi sees it: self, every peer, online/offline counts, direct-or-relay path |
| `tailnet_ping` | `tailscale ping` a peer: pong samples with `latency_ms`, `via`, `direct` (probed with `--until-direct=false` so `count` is honoured) |
| `nixconfig_status` | the nixconfig checkout: branch, HEAD, subject, dirty files, ahead/behind upstream, secrets submodule object `{path, sha, state, in_sync, ref}` |
| `nixconfig_sync` | `git fetch --prune`; `mode=pull` fast-forwards when clean and strictly behind (refuses dirty/diverged), optional submodule update |
| `secrets_list` | key paths of a sops file (never values) — `apikeys`, `secrets`, `taskfile`, `fullsecrets`, `pii` |
| `secrets_insert` | insert a NEW secret through the repo's own `infra:secrets:insert:*` task (submodule commit+push, mirror+drift for secrets.yaml, parent commit+push); `dry_run` validates only; values are never echoed |

Peer joins use the inventory's `tailscale_ip` first, then `tailscale_hostname`, then the
inventory name; a Tailscale duplicate node (`penguin` vs `penguin-1`, same HostName) is
resolved by exact MagicDNS label, then online, then most recent `last_seen`. `last_seen`
is omitted for online peers (their Go zero time) and `tags` is always a list.

Read-only tools never mutate. `secrets_insert` is the only mutating tool: it
runs the same task a person runs, so the write proof, the commit, the mirror
drift gate and the push come with it.

## Auth model

1. A token sent by the caller is checked first (constant-time); a wrong token
   is refused even from the tailnet.
2. Otherwise a tailnet peer is allowed: a direct connection from
   `100.64.0.0/10`, loopback on the host (the operator), or a `tailscale serve`
   proxy (loopback + `X-Forwarded-For` whose right-most entry is the peer).
3. A request carrying Cloudflare's `CF-Connecting-IP` / `CF-Ray` is on the
   public path and never counts as tailnet — whatever source address the
   tunnel used.

## Build

```sh
CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=$(git describe --tags)" -o fleet-mcp .
go test ./...
```

Dependencies at runtime: `tailscale`, `git`, `yq`, `sops`, `task` on PATH;
`NIXCONFIG_DIR` pointing at the nixconfig checkout (default
`/home/devji/Documents/nixconfig`).
