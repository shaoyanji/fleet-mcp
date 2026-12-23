package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

func appflowCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

// appflowRead fetches one board read route (the 6 routes the vhost proxies).
func (s *Server) appflowRead(path string, q url.Values) (json.RawMessage, error) {
	ctx, cancel := appflowCtx()
	defer cancel()
	cl := s.appflowClient()
	if cl == nil || cl.base == "" {
		return nil, errNoUpstream
	}
	return cl.getRaw(ctx, path, q)
}

// appflowSearch reads the search route from the archive API directly: the
// board allowlist does not proxy /api/application-search.
func (s *Server) appflowSearch(q, lim string) ([]map[string]any, error) {
	ctx, cancel := appflowCtx()
	defer cancel()
	cl := s.appflowAPIClient()
	if cl == nil || cl.base == "" {
		return nil, errNoUpstream
	}
	var rows []map[string]any
	if err := cl.get(ctx, "/api/application-search", url.Values{"q": {q}, "lim": {lim}}, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Server) appflowWrite(path string, body any, dry bool) (any, error) {
	if dry {
		return map[string]any{"ok": true, "dry_run": true, "would_run": "POST " + path, "body_fields": bodyKeys(body),
			"note": "nothing was written"}, nil
	}
	if s.cfg.AppflowBearer == "" {
		return nil, fmt.Errorf("appflow: write refused — APPFLOW_BOARD_BEARER is not configured on this server")
	}
	ctx, cancel := appflowCtx()
	defer cancel()
	var out any
	if err := s.appflowClient().send(ctx, "POST", path, body, &out); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "dry_run": false, "operation": "POST " + path, "result": out}, nil
}

// ---- reads ---------------------------------------------------------------

func (s *Server) toolAppflowApplications(args json.RawMessage) (any, error) {
	var a struct {
		Lim int `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_applications: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 50, 500)
	rows, err := s.appflowRead("/api/applications", url.Values{"lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"lim": lim, "limit_clamped": clamped, "applications": rows, "operation": "GET /api/applications"}, nil
}

func (s *Server) toolAppflowSearch(args json.RawMessage) (any, error) {
	var a struct {
		Q   string `json:"q"`
		Lim int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_search: %w", err)
	}
	q := strings.TrimSpace(a.Q)
	if q == "" {
		return nil, fmt.Errorf("appflow_search: q is required (substring of id, company, role, status or notes)")
	}
	if err := checkText("q", q, 200); err != nil {
		return nil, fmt.Errorf("appflow_search: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.appflowSearch(q, fmt.Sprint(lim))
	if err != nil {
		return nil, err
	}
	return map[string]any{"q": q, "lim": lim, "limit_clamped": clamped, "count": len(rows), "matches": rows,
		"operation": "GET /api/application-search"}, nil
}

func (s *Server) toolAppflowPipeline(args json.RawMessage) (any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return nil, fmt.Errorf("appflow_pipeline: %w", err)
	}
	rows, err := s.appflowRead("/api/application-pipeline", nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"pipeline": rows, "operation": "GET /api/application-pipeline"}, nil
}

func (s *Server) toolAppflowApplication(args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_application: %w", err)
	}
	if err := checkSeg("id", a.ID); err != nil {
		return nil, fmt.Errorf("appflow_application: %w", err)
	}
	row, err := s.appflowRead("/api/application-get", url.Values{"id": {a.ID}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": a.ID, "application": row, "operation": "GET /api/application-get"}, nil
}

func (s *Server) toolAppflowApplicationMail(args json.RawMessage) (any, error) {
	var a struct {
		ApplicationID string `json:"application_id"`
		Lim           int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_application_mail: %w", err)
	}
	if err := checkSeg("application_id", a.ApplicationID); err != nil {
		return nil, fmt.Errorf("appflow_application_mail: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.appflowRead("/api/application-mail", url.Values{"applicationId": {a.ApplicationID}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"application_id": a.ApplicationID, "lim": lim, "limit_clamped": clamped, "count": rawArrayLen(rows),
		"mail": rows, "operation": "GET /api/application-mail"}, nil
}

func (s *Server) toolAppflowDiscovered(args json.RawMessage) (any, error) {
	var a struct {
		Lim int `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_discovered: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.appflowRead("/api/applications-discovered", url.Values{"lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"lim": lim, "limit_clamped": clamped, "discovered": rows, "operation": "GET /api/applications-discovered"}, nil
}

func (s *Server) toolAppflowAnalytics(args json.RawMessage) (any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return nil, fmt.Errorf("appflow_analytics: %w", err)
	}
	rows, err := s.appflowRead("/api/application-analytics", nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"analytics": rows, "operation": "GET /api/application-analytics"}, nil
}

// normCompany folds an employer name to a comparison key: lowercase, & → and,
// punctuation to a space, whitespace collapsed.
func normCompany(s string) string {
	repl := strings.NewReplacer("&", " and ", ".", " ", ",", " ", "-", " ", "_", " ", "(", " ", ")", " ", "/", " ")
	f := strings.Fields(strings.ToLower(repl.Replace(s)))
	return strings.Join(f, " ")
}

// toolAppflowEmployerCheck is the dedupe read: it searches the tracker for the
// employer and says whether the record already exists. It never writes.
func (s *Server) toolAppflowEmployerCheck(args json.RawMessage) (any, error) {
	var a struct {
		Company string `json:"company"`
		Role    string `json:"role"`
		Lim     int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_employer_check: %w", err)
	}
	company := strings.TrimSpace(a.Company)
	if company == "" {
		return nil, fmt.Errorf("appflow_employer_check: company is required")
	}
	if err := checkText("company", company, 120); err != nil {
		return nil, fmt.Errorf("appflow_employer_check: %w", err)
	}
	role := strings.TrimSpace(a.Role)
	if err := checkText("role", role, 160); err != nil {
		return nil, fmt.Errorf("appflow_employer_check: %w", err)
	}
	lim, _ := clampInt(a.Lim, 50, 200)
	rows, err := s.appflowSearch(company, fmt.Sprint(lim))
	if err != nil {
		return nil, err
	}
	want := normCompany(company)
	roleKey := strings.ToLower(role)
	exact := []map[string]any{}
	sameRole := []map[string]any{}
	for _, r := range rows {
		c, _ := r["company"].(string)
		have := normCompany(c)
		if have != want && !(want != "" && (strings.Contains(have, want) || strings.Contains(want, have))) {
			continue
		}
		exact = append(exact, r)
		if roleKey != "" {
			if rl, _ := r["role"].(string); strings.Contains(strings.ToLower(rl), roleKey) {
				sameRole = append(sameRole, r)
			}
		}
	}
	verdict := "new"
	switch {
	case len(sameRole) > 0:
		verdict = "duplicate_role"
	case len(exact) > 0:
		verdict = "employer_exists"
	}
	return map[string]any{
		"company": company, "role": role, "verdict": verdict, "searched": len(rows),
		"company_matches": len(exact), "role_matches": len(sameRole),
		"likely_duplicates": sameRole, "same_employer": exact, "candidates": rows,
		"operation": "GET /api/application-search (company substring, filtered by normalised company name)",
	}, nil
}

func (s *Server) toolAppflowPostings(args json.RawMessage) (any, error) {
	var a struct {
		Q        string `json:"q"`
		Source   string `json:"source"`
		Company  string `json:"company"`
		Location string `json:"location"`
		Lane     string `json:"lane"`
		Stage    string `json:"stage"`
		Remote   bool   `json:"remote"`
		Active   *bool  `json:"active"`
		Days     int    `json:"days"`
		Limit    int    `json:"limit"`
		Offset   int    `json:"offset"`
		Sort     string `json:"sort"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_postings: %w", err)
	}
	qv := url.Values{}
	for f, v := range map[string]string{"q": a.Q, "source": a.Source, "company": a.Company, "location": a.Location, "lane": a.Lane, "stage": a.Stage, "sort": a.Sort} {
		if v == "" {
			continue
		}
		if err := checkText(f, v, 200); err != nil {
			return nil, fmt.Errorf("appflow_postings: %w", err)
		}
		qv.Set(f, v)
	}
	if a.Days < 0 || a.Days > 3650 {
		return nil, fmt.Errorf("appflow_postings: days must be 0-3650")
	}
	if a.Offset < 0 {
		return nil, fmt.Errorf("appflow_postings: offset must be >= 0")
	}
	limit, clamped := clampInt(a.Limit, 20, 100)
	qv.Set("limit", fmt.Sprint(limit))
	if a.Offset > 0 {
		qv.Set("offset", fmt.Sprint(a.Offset))
	}
	if a.Days > 0 {
		qv.Set("days", fmt.Sprint(a.Days))
	}
	if a.Remote {
		qv.Set("remote", "1")
	}
	if a.Active != nil && !*a.Active {
		qv.Set("active", "0")
	}
	ctx, cancel := appflowCtx()
	defer cancel()
	cl := s.jobsClient()
	if cl == nil || cl.base == "" {
		return nil, errNoUpstream
	}
	var page map[string]any
	if err := cl.get(ctx, "/api/postings", qv, &page); err != nil {
		return nil, err
	}
	page["limit"] = limit
	page["limit_clamped"] = clamped
	page["operation"] = "GET /api/postings (job-db-scraper)"
	return page, nil
}

func (s *Server) toolAppflowPosting(args json.RawMessage) (any, error) {
	var a struct {
		ID       json.RawMessage `json:"id"`
		MaxChars int             `json:"max_chars"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_posting: %w", err)
	}
	id, err := idArg(a.ID)
	if err != nil {
		return nil, fmt.Errorf("appflow_posting: %w", err)
	}
	maxChars := a.MaxChars
	if maxChars == 0 {
		maxChars = 4000
	}
	if maxChars < 0 || maxChars > 20000 {
		return nil, fmt.Errorf("appflow_posting: max_chars must be 0-20000")
	}
	ctx, cancel := appflowCtx()
	defer cancel()
	cl := s.jobsClient()
	var doc map[string]any
	if err := cl.get(ctx, fmt.Sprintf("/api/postings/%d", id), nil, &doc); err != nil {
		return nil, err
	}
	if p, ok := doc["posting"].(map[string]any); ok {
		if d, ok := p["description"].(string); ok {
			cut, trunc := truncateText(d, maxChars)
			p["description"] = cut
			p["description_length"] = len(d)
			p["description_truncated"] = trunc
		}
	}
	doc["operation"] = "GET /api/postings/{id} (job-db-scraper)"
	return doc, nil
}

func (s *Server) toolAppflowPostingStats(args json.RawMessage) (any, error) {
	var a struct {
		IncludeSources bool `json:"include_sources"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_posting_stats: %w", err)
	}
	ctx, cancel := appflowCtx()
	defer cancel()
	cl := s.jobsClient()
	var stats, sources any
	if err := cl.get(ctx, "/api/stats", nil, &stats); err != nil {
		return nil, err
	}
	out := map[string]any{"stats": stats, "operation": "GET /api/stats (job-db-scraper)"}
	if a.IncludeSources {
		if err := cl.get(ctx, "/api/sources", nil, &sources); err != nil {
			return nil, err
		}
		out["sources"] = sources
		out["operations"] = []string{"GET /api/stats", "GET /api/sources"}
	}
	return out, nil
}

// ---- writes ---------------------------------------------------------------

func (s *Server) toolAppflowUpdate(args json.RawMessage) (any, error) {
	var a struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Stage      string `json:"stage"`
		NextAction string `json:"next_action"`
		Role       string `json:"role"`
		DryRun     bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_update: %w", err)
	}
	if err := checkSeg("id", a.ID); err != nil {
		return nil, fmt.Errorf("appflow_update: %w", err)
	}
	if strings.TrimSpace(a.Status) == "" || strings.TrimSpace(a.Stage) == "" {
		return nil, fmt.Errorf("appflow_update: status and stage are required (the API writes both)")
	}
	for f, v := range map[string]string{"status": a.Status, "stage": a.Stage, "next_action": a.NextAction, "role": a.Role} {
		if err := checkText(f, v, 400); err != nil {
			return nil, fmt.Errorf("appflow_update: %w", err)
		}
	}
	body := map[string]any{"id": a.ID, "status": a.Status, "stage": a.Stage, "nextAction": a.NextAction}
	if a.Role != "" {
		body["role"] = a.Role
	}
	return s.appflowWrite("/api/application-update", body, a.DryRun)
}

func (s *Server) toolAppflowUpsert(args json.RawMessage) (any, error) {
	var a struct {
		ID         string `json:"id"`
		Company    string `json:"company"`
		Role       string `json:"role"`
		Fit        *int   `json:"fit"`
		Status     string `json:"status"`
		Stage      string `json:"stage"`
		Category   string `json:"category"`
		Language   string `json:"language"`
		NextAction string `json:"next_action"`
		ApplyURL   string `json:"apply_url"`
		Origin     string `json:"origin"`
		Notes      string `json:"notes"`
		DryRun     bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_upsert: %w", err)
	}
	if err := checkSeg("id", a.ID); err != nil {
		return nil, fmt.Errorf("appflow_upsert: %w", err)
	}
	for f, v := range map[string]string{"company": a.Company, "role": a.Role, "status": a.Status, "stage": a.Stage} {
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("appflow_upsert: %s is required", f)
		}
	}
	for f, v := range map[string]string{"company": a.Company, "role": a.Role, "status": a.Status, "stage": a.Stage,
		"category": a.Category, "language": a.Language, "next_action": a.NextAction, "apply_url": a.ApplyURL, "origin": a.Origin, "notes": a.Notes} {
		if err := checkText(f, v, 600); err != nil {
			return nil, fmt.Errorf("appflow_upsert: %w", err)
		}
	}
	fit := 0
	if a.Fit != nil {
		fit = *a.Fit
	}
	if fit < 0 || fit > 5 {
		return nil, fmt.Errorf("appflow_upsert: fit must be 0-5")
	}
	// The upsert endpoint requires fit; an omitted fit is refused rather than
	// guessed, because fit is a judgement about the row.
	if a.Fit == nil {
		return nil, fmt.Errorf("appflow_upsert: fit is required (0-5)")
	}
	body := map[string]any{
		"id": a.ID, "company": a.Company, "role": a.Role, "fit": fit, "status": a.Status, "stage": a.Stage,
		"category": a.Category, "language": a.Language, "nextAction": a.NextAction, "applyUrl": a.ApplyURL,
		"origin": a.Origin, "notes": a.Notes,
	}
	return s.appflowWrite("/api/application-upsert", body, a.DryRun)
}

func (s *Server) toolAppflowLink(args json.RawMessage) (any, error) {
	var a struct {
		MessageID     string  `json:"message_id"`
		ApplicationID string  `json:"application_id"`
		MatchedBy     string  `json:"matched_by"`
		Confidence    float64 `json:"confidence"`
		DryRun        bool    `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_link: %w", err)
	}
	if strings.TrimSpace(a.MessageID) == "" {
		return nil, fmt.Errorf("appflow_link: message_id is required (the RFC Message-ID string)")
	}
	if err := checkText("message_id", a.MessageID, 500); err != nil {
		return nil, fmt.Errorf("appflow_link: %w", err)
	}
	if err := checkSeg("application_id", a.ApplicationID); err != nil {
		return nil, fmt.Errorf("appflow_link: %w", err)
	}
	mb := a.MatchedBy
	if mb == "" {
		mb = "agent"
	}
	if err := checkText("matched_by", mb, 120); err != nil {
		return nil, fmt.Errorf("appflow_link: %w", err)
	}
	if a.Confidence < 0 || a.Confidence > 1 {
		return nil, fmt.Errorf("appflow_link: confidence must be 0-1")
	}
	return s.appflowWrite("/api/application-link", map[string]any{
		"messageId": a.MessageID, "applicationId": a.ApplicationID, "matchedBy": mb, "confidence": a.Confidence}, a.DryRun)
}

func (s *Server) toolAppflowUnlink(args json.RawMessage) (any, error) {
	var a struct {
		MessageID     string `json:"message_id"`
		ApplicationID string `json:"application_id"`
		DryRun        bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("appflow_unlink: %w", err)
	}
	if strings.TrimSpace(a.MessageID) == "" {
		return nil, fmt.Errorf("appflow_unlink: message_id is required")
	}
	if err := checkText("message_id", a.MessageID, 500); err != nil {
		return nil, fmt.Errorf("appflow_unlink: %w", err)
	}
	if err := checkSeg("application_id", a.ApplicationID); err != nil {
		return nil, fmt.Errorf("appflow_unlink: %w", err)
	}
	return s.appflowWrite("/api/application-unlink", map[string]any{
		"messageId": a.MessageID, "applicationId": a.ApplicationID}, a.DryRun)
}
