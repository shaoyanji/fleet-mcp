package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// nixconfig_check — the bounded gate runner. control has a small CPU budget and 11 GiB: a
// gate that compiles or evaluates the whole flake is not a read, it is an
// incident, so the runner is an ALLOWLIST of leaf gates that were each measured
// read-only, one at a time (single-flight), under oom-guard.sh. `checks:flake`,
// `checks:boot`, `checks:build:route` and `checks:nix:fix` are refused by name
// with the reason.

var checkAllowlist = map[string]string{
	"sops:drift":         "checks:sops:drift",
	"inventory:compiled": "checks:inventory:compiled",
	"registry:compiled":  "checks:registry:compiled",
	"tasks":              "checks:tasks",
	"policies":           "checks:policies",
	"notes":              "checks:notes",
	"nix:lint":           "checks:nix:lint",
	"prose":              "checks:prose",
	"docs:budget":        "checks:prose",
	"flake:transitive":   "checks:flake:transitive",
	"closure:budget":     "checks:closure:budget",
	"sentinel:ledger":    "checks:sentinel:ledger",
	"ports":              "checks:ports",
	"intents":            "checks:intents",
	"kg":                 "checks:kg",
}

var checkRefusals = map[string]string{
	"checks:flake":       "evaluates the whole flake: the 23-configuration eval is the SIGKILL-137 bomb this host cannot take",
	"flake":              "evaluates the whole flake: the 23-configuration eval is the SIGKILL-137 bomb this host cannot take",
	"checks:boot":        "host gate that runs boot-check.sh (builds a boot closure)",
	"boot":               "host gate that runs boot-check.sh (builds a boot closure)",
	"checks:build:route": "cache gate that substitutes a full closure",
	"build:route":        "cache gate that substitutes a full closure",
	"checks:nix:fix":     "mutating: rewrites files",
	"nix:fix":            "mutating: rewrites files",
	"quick":              "checks:quick fans out ~20 evals in parallel; individual targets are run one at a time instead",
	"checks:quick":       "checks:quick fans out ~20 evals in parallel; individual targets are run one at a time instead",
}

// gateMu is the server-side single-flight for Nix work on a a small CPU budget host.
var gateMu sync.Mutex

func allowlistNames() []string {
	out := make([]string, 0, len(checkAllowlist))
	for k := range checkAllowlist {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Server) toolNixconfigCheck(args json.RawMessage) (any, error) {
	var a struct {
		Target         string `json:"target"`
		Host           string `json:"host"`
		AllowPreserved bool   `json:"allow_preserved"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_check: %w", err)
	}
	target := strings.TrimSpace(a.Target)
	if target == "" {
		return nil, fmt.Errorf("nixconfig_check: target is required (INVALID_REQUEST); allowed: host, %s", strings.Join(allowlistNames(), ", "))
	}
	if reason, no := checkRefusals[target]; no {
		return nil, fmt.Errorf("nixconfig_check: %s is refused: %s; allowed: host, %s", target, reason, strings.Join(allowlistNames(), ", "))
	}
	if target == "checks:host" || strings.HasPrefix(target, "checks:") {
		// accept a full task name only when it maps onto the allowlist
		short := strings.TrimPrefix(target, "checks:")
		if _, ok := checkAllowlist[short]; !ok && short != "host" {
			if reason, no := checkRefusals[target]; no {
				return nil, fmt.Errorf("nixconfig_check: %s is refused: %s; allowed: host, %s", target, reason, strings.Join(allowlistNames(), ", "))
			}
			return nil, fmt.Errorf("nixconfig_check: unknown target %q (INVALID_REQUEST); allowed: host, %s", a.Target, strings.Join(allowlistNames(), ", "))
		}
		target = short
	}

	if target != "host" {
		if _, ok := checkAllowlist[target]; !ok {
			return nil, fmt.Errorf("nixconfig_check: unknown target %q (INVALID_REQUEST); allowed: host, %s", a.Target, strings.Join(allowlistNames(), ", "))
		}
	}
	host := strings.ToLower(strings.TrimSpace(a.Host))
	var taskName string
	timeout := 180 * time.Second

	if target == "host" {
		if host == "" {
			return nil, errors.New("nixconfig_check: target=host needs host (INVALID_REQUEST)")
		}
		_, hosts, err := s.inventory()
		if err != nil {
			return nil, fmt.Errorf("nixconfig_check: %w", err)
		}
		h, ok := hosts[host]
		if !ok {
			names := make([]string, 0, len(hosts))
			for n := range hosts {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("nixconfig_check: unknown host %q (INVALID_REQUEST); hosts: %s", a.Host, strings.Join(names, ", "))
		}
		hm, _ := h.(map[string]any)
		status := str(hm, "status")
		if status == "preserved" && !a.AllowPreserved {
			return nil, fmt.Errorf("nixconfig_check: %s is status=preserved — a preserved host is not evaluated without allow_preserved=true", host)
		}
		if status == "preserved" {
			// still routed through the same bounded path; the caller opted in
		}
		kind := str(hm, "kind")
		if kind != "nixos" {
			return nil, fmt.Errorf("nixconfig_check: %s is a %s host; checks:host evaluates NixOS configurations only", host, kind)
		}
		taskName = "checks:host"
		timeout = 300 * time.Second
	} else {
		taskName = checkAllowlist[target]
		if target == "kg" || target == "flake:transitive" {
			timeout = 240 * time.Second
		}
	}

	// single-flight: refuse rather than queue Nix work on a small CPU budget.
	if !gateMu.TryLock() {
		return nil, errors.New("nixconfig_check: another gate is running (single-flight on control's a small CPU budget). Retry when it returns.")
	}
	defer gateMu.Unlock()

	head, _ := s.git("rev-parse", "HEAD")
	since := time.Now()
	argv := []string{"scripts/task/oom-guard.sh", "--timeout", fmt.Sprintf("%d", int(timeout.Seconds())),
		"--label", "fleet-mcp:" + target, "--", "task", taskName}
	if target == "host" {
		argv = append(argv, "HOST="+host, "MODE=eval")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout+45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", argv...)
	cmd.Dir = s.cfg.RepoDir
	// max-jobs = 0: nothing may be BUILT for this gate; evaluation only.
	cmd.Env = append(os.Environ(), "NIX_CONFIG=max-jobs = 0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	dur := time.Since(start)
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if ctx.Err() != nil {
			code = 124
		} else {
			code = 127
		}
	}
	res := map[string]any{
		"target": target, "task": taskName, "passed": code == 0, "exit_code": code,
		"duration_ms": dur.Milliseconds(), "head_sha": head,
		"started_at": since.UTC().Format(time.RFC3339),
	}
	if target == "host" {
		res["host"] = host
		res["mode"] = "eval"
		res["allow_preserved"] = a.AllowPreserved
	}
	if ctx.Err() != nil {
		res["timed_out"] = true
	}
	// bounded tails: 8 KiB together, split; the flag says what was cut
	outTail, outCut := tailText(stdout.String(), 6<<10)
	errTail, errCut := tailText(stderr.String(), 2<<10)
	res["stdout_tail"] = outTail
	res["stderr_tail"] = errTail
	res["truncated"] = outCut || errCut
	res["stdout_bytes"] = stdout.Len()
	res["stderr_bytes"] = stderr.Len()
	res["guard"] = "scripts/task/oom-guard.sh"
	res["env"] = "NIX_CONFIG=max-jobs = 0"
	return res, nil
}

// tailText keeps the last max bytes of a command's output, cut on a rune
// boundary, and reports whether anything was dropped.
func tailText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := len(s) - max
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return "…" + s[cut:], true
}
