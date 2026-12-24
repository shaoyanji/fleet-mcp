# harness-v050 — fleet-mcp becomes the dendritic harness (flake-built, flake-hosted)

Status: OPEN (2026-12-24). Owner: pane-a pane agents:1.1. Author: fleet steward.

## Why

`fleet-mcp` (this repo, public, Go) is deployed today by `taskfiles/fleet-mcp.yml`:
it curls the GitHub release asset onto control and drops it in `~/fleet-mcp/bin`.
That is a manual side door: not a Nix package, not reproducible, not what
nixconfig does for every other service. The fleet also has no single tree view
of who is working on what across machines.

## Phase 1 — the flake (this is the acceptance gate)

1. `flake.nix` in this repo, nixpkgs input pinned, that builds the server with
   Nix's Go builder (`buildGoModule`, `vendorHash`, `ldflags -X main.version=...`):
   - `packages.<system>.default` and `.fleet-mcp` for `x86_64-linux` and
     `aarch64-linux` (control is aarch64, relay x86_64);
   - `apps.<system>.default` running the built binary;
   - `checks.<system>.test` = the Go test suite built by nix;
   - `devShells.<system>.default` with go + gofmt/gopls for contributors.
2. CI/CD on the public repo (GitHub Actions is fine — public repo, free runners):
   - on push/PR: `nix build .#checks.<arch>.test` (or `nix flake check`),
     `gofmt -l`, `go vet`;
   - on tag `v*`: build the nix package for `aarch64-linux` and `x86_64-linux`,
     keep publishing the two release assets (the existing release.yml flow must
     keep working — nixconfig's deploy still verifies asset md5), and record the
     nix store path.
   - Secrets stay out of CI: no sops keys, no tokens in the workspace. The
     repo is PUBLIC and stays public unless you find real PII in the tree; if
     you do, stop and report it instead of pushing.
3. A skill in this repo: `skills/fleet-mcp/SKILL.md` (Hermes format: YAML
   frontmatter with `name`, `description` = "Use when ...", then the body):
   when to call the fleet tools, auth (bearer token or tailnet), the safety
   rules (dry_run, denied hosts, secrets never exposed), and the tool map.
   Keep it a procedure, not a changelog.

## Phase 2 — nixconfig hosts it the flake way (control)

- nixconfig gets the package from this repo's flake (pinned rev/input in
  `flake.lock`, or `builtins.fetchTarball` if that is the repo's existing
  shape — follow the repo's own flake-input convention, do not invent a
  second one) exposing `fleet-mcp` and a module that declares control's
  `systemd.user.services.fleet-mcp` with `ExecStart = ${fleet-mcp}/bin/fleet-mcp`.
- The env file stays `~/.config/fleet-mcp/env` written from sops
  (`FLEET.MCP.TOKEN`, `APPFLOW_BOARD_BEARER`, `AGENT_TURNS_TOKEN`); never argv,
  never in the store.
- Keep `taskfiles/fleet-mcp.yml` working for env/secrets/smoke; the binary
  stops being a hand-copied release asset.
- Gate: `checks:host HOST=control MODE=eval` stays green; the live unit runs the
  nix store path (`readlink /proc/<pid>/exe`).

## Phase 3 — the dendritic multiagent multi-machine harness

The direction, to be built in slices, not in one commit: fleet-mcp is the
trunk of a dendritic harness — one MCP endpoint where branches are machines
(control, relay, host-a, host-c …), twigs are lanes (agent panes, services,
jobs), leaves are live subjects (agent turns, sentinel states, gates).

First slice (read-only, ships in v0.5.0): a `fleet_tree` tool that returns
the harness as one tree — host → lanes/panes and running work → latest
subject state — joined from the compiled inventory, the pane roster, the
sentinel peers and the agent-turns ledger. Bounded, dry by nature, no writes.
The skill from Phase 1 documents it. Later slices: `fleet_dispatch` (hand a
subject to a lane on a named machine), harness-wide leases. Design notes go
in `docs/ARCHITECTURE.md`; no new external deps beyond what Go stdlib gives
you, unless a slice truly needs it.

## Acceptance (report this back, no prose-only claims)

- `git log` shows the flake commit, CI link/run id green on the tag;
- `nix build .#fleet-mcp` succeeds on control (aarch64) and reports the store
  path + `--version` of the built binary;
- with nixconfig: `checks:host HOST=control MODE=eval` rc=0 and `readlink
  /proc/<pid>/exe` of the running unit points into /nix/store;
- the skill file exists and is referenced from README;
- `fleet_tree` answers on the live MCP (or Phase 3 is explicitly deferred in
  the report with the reason).
