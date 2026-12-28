// Code vendored from tf2mcp 86c4e86bf7e5f1fc468bb6ea928d5505316100c2 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

package tf2mcp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MCP is a stateless JSON-RPC 2.0 MCP server (tools only) over a fixed tool
// list. Its protocol behavior follows fleet-mcp's handle(): the same version
// negotiation, capabilities, result/error shapes and error codes. Tools from
// Build can be served alone or next to hand-written ones by appending Tools.
type MCP struct {
	Name    string // serverInfo.name, default "tf2mcp"
	Version string // serverInfo.version
	Tools   []Tool
	// Logger receives one line per request (method, tool name, never arguments
	// or results). Nil discards.
	Logger *slog.Logger
	// WriteTimeout bounds one HTTP response; it must exceed the longest task
	// timeout. Default 120s.
	WriteTimeout time.Duration
}

// rpcRequest is one decoded JSON-RPC message. HasID is false for notifications.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (m *MCP) logger() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (m *MCP) name() string {
	if m.Name != "" {
		return m.Name
	}
	return "tf2mcp"
}

func toolResult(v any, isErr bool) map[string]any {
	b, _ := json.Marshal(v)
	r := map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}}
	if isErr {
		r["isError"] = true
	}
	return r
}

func toolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": msg}},
		"isError": true,
	}
}

// Handle answers one JSON-RPC method with a result or an error object.
func (m *MCP) Handle(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		pv := "2024-11-05"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18":
			pv = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": m.name(), "version": m.Version},
			"instructions": "Allowlisted go-task tasks as tools. Read tools run directly. Mutate tools default to dry_run=true " +
				"and only print the commands; set dry_run=false to run. Call tools/list for the set.",
		}, nil
	case "tools/list":
		t := []map[string]any{}
		for _, tl := range m.Tools {
			t = append(t, map[string]any{"name": tl.Name, "description": tl.Description, "inputSchema": tl.InputSchema})
		}
		return map[string]any{"tools": t}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &RPCError{-32602, "invalid params: " + err.Error()}
		}
		for _, tl := range m.Tools {
			if tl.Name != p.Name {
				continue
			}
			if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
				p.Arguments = json.RawMessage(`{}`)
			}
			res, err := tl.Run(ctx, p.Arguments)
			if err != nil {
				return toolError(err.Error()), nil
			}
			// A task that ran and failed is reported as an error result too, with
			// the full JSON (exit code and output) as the text.
			return toolResult(res, !res.OK), nil
		}
		return nil, &RPCError{-32602, "unknown tool: " + p.Name}
	case "ping":
		return map[string]any{}, nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	case "logging/setLevel":
		return map[string]any{}, nil
	}
	return nil, &RPCError{-32601, "method not found"}
}

func errResp(id json.RawMessage, code int, msg string) map[string]any {
	var rid any
	if len(id) > 0 {
		rid = id
	}
	return map[string]any{"jsonrpc": "2.0", "id": rid, "error": &RPCError{code, msg}}
}

// one handles a single decoded message. It returns nil for notifications.
func (m *MCP) one(ctx context.Context, raw json.RawMessage) map[string]any {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return errResp(nil, -32600, "invalid request")
	}
	isNotification := len(req.ID) == 0 || strings.HasPrefix(req.Method, "notifications/")
	if req.Method == "" {
		if isNotification {
			return nil
		}
		return errResp(req.ID, -32600, "invalid request: method is required")
	}
	if isNotification {
		m.logger().Info("notification", "method", req.Method)
		return nil
	}
	toolName := ""
	if req.Method == "tools/call" {
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &p)
		toolName = p.Name
	}
	res, rerr := m.Handle(ctx, req.Method, req.Params)
	m.logger().Info("rpc", "method", req.Method, "tool", toolName, "error", rerr != nil)
	if rerr != nil {
		return errResp(req.ID, rerr.Code, rerr.Message)
	}
	return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}
}

// HandleMessage handles one JSON-RPC message or batch and returns the encoded
// response, or nil when there is nothing to send (notifications). Batches are
// supported; a batch of only notifications yields nil. Invalid JSON yields a
// -32700 error and ok=false so HTTP callers can answer 400.
func (m *MCP) HandleMessage(ctx context.Context, msg []byte) (resp []byte, ok bool) {
	trim := strings.TrimSpace(string(msg))
	if !json.Valid([]byte(trim)) || trim == "" {
		b, _ := json.Marshal(errResp(nil, -32700, "parse error"))
		return b, false
	}
	if strings.HasPrefix(trim, "[") {
		var batch []json.RawMessage
		if err := json.Unmarshal([]byte(trim), &batch); err != nil || len(batch) == 0 {
			b, _ := json.Marshal(errResp(nil, -32600, "invalid request: empty batch"))
			return b, true
		}
		out := []map[string]any{}
		for _, item := range batch {
			if r := m.one(ctx, item); r != nil {
				out = append(out, r)
			}
		}
		if len(out) == 0 {
			return nil, true
		}
		b, _ := json.Marshal(out)
		return b, true
	}
	r := m.one(ctx, json.RawMessage(trim))
	if r == nil {
		return nil, true
	}
	b, _ := json.Marshal(r)
	return b, true
}

// maxLine is the largest accepted stdio message (same 1 MiB as HTTP).
const maxLine = 1 << 20

// ServeStdio reads newline-delimited JSON-RPC from r and writes one response
// line per request to w. It returns nil on EOF. A line over 1 MiB gets one
// error response and ends the session. Logs go to m.Logger only.
func (m *MCP) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	ctx = WithCaller(ctx, "stdio")
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		resp, _ := m.HandleMessage(ctx, line)
		if resp == nil {
			continue
		}
		if _, err := w.Write(append(resp, '\n')); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			resp, _ := json.Marshal(errResp(nil, -32600, "request exceeds 1 MiB"))
			w.Write(append(resp, '\n'))
		}
		return err
	}
	return nil
}

// ---- HTTP -------------------------------------------------------------------

func jsonResp(w http.ResponseWriter, v any, status int) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// authorized checks "Authorization: Bearer <token>" in constant time. An empty
// token means no auth (only allowed on loopback, see CheckListenAddr).
func authorized(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return false
	}
	got := sha256.Sum256([]byte(strings.TrimSpace(h[7:])))
	want := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// originOK blocks browser pages on other origins from reaching a loopback
// server without a token (DNS rebinding). Requests without Origin are allowed.
func originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Handler returns the HTTP handler: POST / (JSON-RPC, JSON response mode),
// GET /healthz, everything else 405/404. token is the required bearer token;
// empty disables auth.
func (m *MCP) Handler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonResp(w, map[string]any{"status": "ok", "service": m.name(), "version": m.Version, "tools": len(m.Tools)}, http.StatusOK)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if !authorized(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+m.name()+`"`)
			jsonResp(w, errResp(nil, -32001, "unauthorized: send Authorization: Bearer <token>"), http.StatusUnauthorized)
			return
		}
		if token == "" && !originOK(r) {
			jsonResp(w, errResp(nil, -32001, "forbidden origin"), http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed: POST JSON-RPC to / (stateless, JSON responses only)", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLine))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				jsonResp(w, errResp(nil, -32700, "request body exceeds 1 MiB"), http.StatusRequestEntityTooLarge)
				return
			}
			jsonResp(w, errResp(nil, -32700, "parse error"), http.StatusBadRequest)
			return
		}
		resp, ok := m.HandleMessage(WithCaller(r.Context(), "http"), body)
		switch {
		case !ok:
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write(append(resp, '\n'))
		case resp == nil:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("content-type", "application/json")
			w.Write(append(resp, '\n'))
		}
	})
	return http.MaxBytesHandler(mux, maxLine)
}

// CheckListenAddr refuses a non-loopback address without a token.
func CheckListenAddr(addr, token string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad listen address %q: want host:port", addr)
	}
	loop := host == "localhost"
	if ip := net.ParseIP(host); ip != nil {
		loop = ip.IsLoopback()
	}
	if !loop && token == "" {
		return fmt.Errorf("refusing to listen on %q without a token: set TF2MCP_TOKEN or bind 127.0.0.1", addr)
	}
	return nil
}

// ListenAndServe serves Handler on addr until ctx ends, then drains for up to
// 10 seconds. Timeouts follow fleet-mcp, with the write timeout raised to cover
// long tasks.
func (m *MCP) ListenAndServe(ctx context.Context, addr, token string) error {
	if err := CheckListenAddr(addr, token); err != nil {
		return err
	}
	wt := m.WriteTimeout
	if wt <= 0 {
		wt = 120 * time.Second
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           m.Handler(token),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      wt,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}
