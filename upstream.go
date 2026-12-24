package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	redactMu  sync.Mutex
	redactSet = map[string]bool{}
)

// registerSecret adds a credential to the process-wide redaction set.
func registerSecret(s string) {
	if len(s) >= 4 {
		redactMu.Lock()
		redactSet[s] = true
		redactMu.Unlock()
	}
}

// redactSecrets replaces every registered credential with <redacted>.
func redactSecrets(s string) string {
	redactMu.Lock()
	defer redactMu.Unlock()
	for k := range redactSet {
		s = strings.ReplaceAll(s, k, "<redacted>")
	}
	return s
}

// upstream is one loopback/tailnet HTTP API on control that a tool reads
// through: a base URL, an optional bearer and a client with a hard timeout and
// a response cap. Base URLs come from the environment with loopback defaults —
// no tool ever takes a URL from its arguments, so there is no SSRF surface.
type upstream struct {
	name   string
	base   string
	token  string
	client *http.Client
	cap    int64
}

func newUpstream(name, base, token string, capBytes int64) *upstream {
	return &upstream{
		name:  name,
		base:  strings.TrimRight(base, "/"),
		token: token,
		client: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        8,
				IdleConnTimeout:     30 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
			},
		},
		cap: capBytes,
	}
}

// redact strips a credential from any text this process could surface: the
// client's own token and every credential the server knows (one upstream's
// error body can quote another's header).
func (u *upstream) redact(s string) string {
	if u.token != "" && len(u.token) >= 4 {
		s = strings.ReplaceAll(s, u.token, "<redacted>")
	}
	return redactSecrets(s)
}

// do performs one request against a fixed path and returns the raw body
// bounded by u.cap. Non-2xx is an error carrying status and at most 300 bytes
// of the upstream body, redacted.
func (u *upstream) do(ctx context.Context, method, path string, q url.Values, body any) ([]byte, int, error) {
	if u.base == "" {
		return nil, 0, fmt.Errorf("%s: no base URL configured", u.name)
	}
	target := u.base + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: encode request: %w", u.name, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %s", u.name, u.redact(err.Error()))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "fleet-mcp/"+version)
	if u.token != "" {
		req.Header.Set("Authorization", "Bearer "+u.token)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %s", u.name, u.redact(err.Error()))
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, u.cap+1)
	b, rerr := io.ReadAll(limited)
	if rerr != nil {
		return nil, resp.StatusCode, fmt.Errorf("%s: read: %s", u.name, u.redact(rerr.Error()))
	}
	if int64(len(b)) > u.cap {
		return nil, resp.StatusCode, fmt.Errorf("%s: response exceeds %d byte cap", u.name, u.cap)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(b))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return b, resp.StatusCode, fmt.Errorf("%s: %s %s → %d %s", u.name, method, path, resp.StatusCode, u.redact(snippet))
	}
	return b, resp.StatusCode, nil
}

// get decodes a GET into v.
func (u *upstream) get(ctx context.Context, path string, q url.Values, v any) error {
	b, _, err := u.do(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	if v == nil {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: decode %s: %w", u.name, path, err)
	}
	return nil
}

// getRaw is get without decoding — for tools that reshape the document.
func (u *upstream) getRaw(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	b, _, err := u.do(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	if !json.Valid(b) {
		return nil, fmt.Errorf("%s: %s returned non-JSON", u.name, path)
	}
	return json.RawMessage(b), nil
}

// send posts/puts/deletes body and decodes the answer into v (v may be nil).
func (u *upstream) send(ctx context.Context, method, path string, body any, v any) error {
	b, _, err := u.do(ctx, method, path, nil, body)
	if err != nil {
		return err
	}
	if v == nil || len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		// A write that succeeded but answered non-JSON is still a success; the
		// caller sees the raw text.
		return fmt.Errorf("%s: decode %s: %w", u.name, path, err)
	}
	return nil
}

var (
	segRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+-]{0,199}$`)
	numRe   = regexp.MustCompile(`^[0-9]{1,12}$`)
	queryRe = regexp.MustCompile(`^[^\x00-\x1f\x7f]{0,300}$`)
)

// checkSeg validates one path segment that came from a caller: an opaque id
// (application id, employer slug). No slashes, no dots-only, no control chars.
func checkSeg(field, s string) error {
	if s == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, "/\\\x00") || !segRe.MatchString(s) {
		return fmt.Errorf("%s is not a valid id (allowed: letters, digits, . _ : @ + -; max 200 chars)", field)
	}
	return nil
}

// checkNum validates a numeric id given as a string or number.
func checkNum(field, s string) (int64, error) {
	if !numRe.MatchString(s) {
		return 0, fmt.Errorf("%s must be a non-negative integer", field)
	}
	return strconv.ParseInt(s, 10, 64)
}

// checkText validates a free-text query value: bounded and no control chars.
func checkText(field, s string, max int) error {
	if len(s) > max {
		return fmt.Errorf("%s is longer than %d characters", field, max)
	}
	if !queryRe.MatchString(s) {
		return fmt.Errorf("%s contains control characters", field)
	}
	return nil
}

// clampInt bounds a caller's limit into [1, max] with a default; returns the
// value used and whether the caller's value was out of range.
func clampInt(v, def, max int) (int, bool) {
	if v <= 0 {
		return def, v < 0
	}
	if v > max {
		return max, true
	}
	return v, false
}

// truncateText shortens a string and reports whether it was cut, so a response
// can carry body_truncated without the caller diffing lengths.
func truncateText(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 { // do not split a UTF-8 rune
		cut--
	}
	return s[:cut] + "…", true
}

// strList renders []string as [] instead of null in JSON.
func strList(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// mustRaw marshals a small map for a tool result (never fails on JSON-safe data).
func mustRaw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

var errNoUpstream = errors.New("upstream not configured")

// rawArrayLen is len for a JSON array held as raw bytes; -1 when the value is
// not an array (an object or a scalar), so a count is never a guess.
func rawArrayLen(raw json.RawMessage) int {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		return len(arr)
	}
	return -1
}
