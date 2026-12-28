package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shaoyanji/fleet-mcp/internal/tf2mcp"
)

// The `tasks` toolset turns an allowlisted subset of go-task tasks into MCP
// tools through the vendored tf2mcp package. It is opt-in: FLEET_TOOLSETS=all
// does not select it, only an explicit `tasks` entry does.

// optInToolsets are never selected by "all" or the empty default.
var optInToolsets = map[string]bool{"tasks": true}

// generatedTools records the names of tools generated for the tasks toolset
// (name -> mutating). toolsetOf and isMutatingTool consult it. Generated names
// never equal a built-in name because collisions are skipped when building.
var generatedTools = struct {
	sync.RWMutex
	m map[string]bool
}{m: map[string]bool{}}

func isTaskTool(name string) bool {
	generatedTools.RLock()
	defer generatedTools.RUnlock()
	_, ok := generatedTools.m[name]
	return ok
}

// isMutatingTool reports whether a tool can change state: the fixed
// mutatingTools set plus generated tasks tools in mutate mode.
func isMutatingTool(name string) bool {
	if mutatingTools[name] {
		return true
	}
	generatedTools.RLock()
	defer generatedTools.RUnlock()
	return generatedTools.m[name]
}

func (s *Server) tasksAllowlistPath() string {
	if p := strings.TrimSpace(s.cfg.TasksAllowlist); p != "" {
		return expandHome(p)
	}
	return filepath.Join(s.cfg.RepoDir, "tf2mcp.toml")
}

// taskTools returns the generated tools, building them once and only when the
// `tasks` toolset is active, so the default surface never touches the
// allowlist or the task binary. existing is the rest of the catalog; a
// generated tool whose name is already taken is skipped.
func taskTools(s *Server, existing []tool) []tool {
	if s.cfg == nil || !s.activeToolsets()["tasks"] {
		return nil
	}
	s.tasksOnce.Do(func() { s.tasksBuilt = s.buildTaskTools(existing) })
	return s.tasksBuilt
}

func (s *Server) buildTaskTools(existing []tool) []tool {
	path := s.tasksAllowlistPath()
	al, err := tf2mcp.LoadAllowlist(path)
	if err != nil {
		slog.Warn("tasks toolset: no tools, allowlist unusable", "path", path, "err", redactPaneText(err.Error()))
		return nil
	}
	if _, err := exec.LookPath("task"); err != nil {
		slog.Warn("tasks toolset: no tools, `task` binary not found on PATH")
		return nil
	}
	al.Server.Dir = s.cfg.RepoDir
	al.Server.AuditLog = expandHome(s.cfg.TasksAuditLog)
	opts := tf2mcp.Options{ReadOnly: s.cfg.ReadOnly, Redact: redactPaneText}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d, err := tf2mcp.Discover(ctx, al.Server, opts)
	if err != nil {
		slog.Warn("tasks toolset: no tools, task discovery failed", "err", redactPaneText(err.Error()))
		return nil
	}
	built, err := tf2mcp.Build(al, d, opts)
	if err != nil {
		slog.Warn("tasks toolset: no tools, build failed", "err", redactPaneText(err.Error()))
		return nil
	}
	for _, r := range built.Refused {
		slog.Warn("tasks toolset: task refused", "task", r.Task, "reason", redactPaneText(r.Reason))
	}
	for _, w := range built.Warnings {
		slog.Warn("tasks toolset: " + redactPaneText(w))
	}
	taken := map[string]bool{}
	for _, tl := range existing {
		taken[tl.Name] = true
	}
	var out []tool
	for _, gt := range built.Tools {
		if taken[gt.Name] {
			slog.Warn("tasks toolset: tool name collides with an existing tool, skipped", "tool", gt.Name, "task", gt.Task)
			continue
		}
		taken[gt.Name] = true
		gt := gt
		generatedTools.Lock()
		generatedTools.m[gt.Name] = gt.Mode == tf2mcp.ModeMutate
		generatedTools.Unlock()
		out = append(out, tool{
			Name:   gt.Name,
			Desc:   gt.Description,
			Schema: gt.InputSchema,
			Run: func(args json.RawMessage) (any, error) {
				res, err := gt.Run(tf2mcp.WithCaller(context.Background(), "fleet-mcp"), args)
				if err != nil {
					return nil, err
				}
				return res, nil
			},
		})
	}
	return out
}
