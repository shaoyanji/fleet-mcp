package main

import (
	"fmt"
	"strconv"
	"strings"
)

// upstreamSet is the five loopback APIs the namespaced tools talk to. Built
// once per Server; the tokens come from the environment only.
type upstreamSet struct {
	atlas      *upstream
	appflow    *upstream // the board vhost (bearer-gated writes)
	appflowAPI *upstream // the archive API behind it (reads the board does not proxy)
	jobs       *upstream
	turns      *upstream
}

func (s *Server) upstreams() *upstreamSet {
	s.once.Do(func() {
		registerSecret(s.cfg.Token)
		registerSecret(s.cfg.AppflowBearer)
		registerSecret(s.cfg.AgentTurnsToken)
		s.up = &upstreamSet{
			atlas:      newUpstream("mail-atlas", s.cfg.MailAtlasURL, "", 8<<20),
			appflow:    newUpstream("appflow", s.cfg.AppflowURL, s.cfg.AppflowBearer, 4<<20),
			appflowAPI: newUpstream("appflow-api", s.cfg.AppflowAPIURL, "", 4<<20),
			jobs:       newUpstream("job-db-scraper", s.cfg.JobsURL, "", 8<<20),
			turns:      newUpstream("agent-turns", s.cfg.AgentTurnsURL, s.cfg.AgentTurnsToken, 4<<20),
		}
	})
	return s.up
}

func (s *Server) atlasClient() *upstream      { return s.upstreams().atlas }
func (s *Server) appflowClient() *upstream    { return s.upstreams().appflow }
func (s *Server) appflowAPIClient() *upstream { return s.upstreams().appflowAPI }
func (s *Server) jobsClient() *upstream       { return s.upstreams().jobs }
func (s *Server) turnsClient() *upstream      { return s.upstreams().turns }

// idArg accepts a JSON number or a numeric string (LLMs send both) and returns
// a non-negative integer id.
func idArg(raw []byte) (int64, error) {
	b := strings.TrimSpace(string(raw))
	if b == "" || b == "null" {
		return 0, fmt.Errorf("id is required")
	}
	b = strings.Trim(b, "\"")
	if !numRe.MatchString(b) {
		return 0, fmt.Errorf("id must be a non-negative integer (got %q)", b)
	}
	return strconv.ParseInt(b, 10, 64)
}
