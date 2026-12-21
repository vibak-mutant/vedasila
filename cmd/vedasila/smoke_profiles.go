package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
)

type smokeCanary struct {
	Repo  string `json:"repo"`
	Query string `json:"query"`
	Path  string `json:"path,omitempty"`
}

type smokeDocument struct {
	Repo string `json:"repo"`
	Path string `json:"path"`
}

type smokeTOC struct {
	smokeDocument
	Headings []string `json:"headings"`
}

type smokeProfile struct {
	API                   string         `json:"api"`
	Metrics               string         `json:"metrics,omitempty"`
	FreshnessRepo         string         `json:"freshness_repo,omitempty"`
	Public                string         `json:"public,omitempty"`
	Issuer                string         `json:"issuer,omitempty"`
	Scope                 string         `json:"scope,omitempty"`
	Site                  string         `json:"site,omitempty"`
	PublicationQuery      string         `json:"publication_query,omitempty"`
	RequireHomepage       bool           `json:"require_homepage,omitempty"`
	AllowRerankFallback   bool           `json:"allow_rerank_fallback,omitempty"`
	RetryEmbeddingTimeout bool           `json:"retry_embedding_timeout,omitempty"`
	Canaries              []smokeCanary  `json:"canaries"`
	Document              *smokeDocument `json:"document,omitempty"`
	TOC                   *smokeTOC      `json:"toc,omitempty"`
	ScheduleOffset        *int           `json:"schedule_offset_minutes,omitempty"`
}

var smokeIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func loadSmokeProfile(file, name string) (smokeProfile, error) {
	var empty smokeProfile
	if file == "" {
		return empty, errors.New("set MCP_SMOKE_PROFILES_FILE or --profiles-file")
	}
	f, err := os.Open(file)
	if err != nil {
		return empty, errors.New("cannot open smoke profiles file")
	}
	defer f.Close()
	var profiles map[string]smokeProfile
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&profiles) != nil || dec.Decode(new(any)) != io.EOF {
		return empty, errors.New("invalid smoke profiles JSON or unknown field")
	}
	p, ok := profiles[name]
	if !smokeIdentifier.MatchString(name) || !ok {
		return empty, errors.New("unknown smoke profile")
	}
	if err := p.validate(); err != nil {
		return empty, err
	}
	return p, nil
}

func smokeURL(raw string, origin bool) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return false
	}
	return !origin || u.Path == ""
}

func (p smokeProfile) validate() error {
	if !smokeURL(p.API, true) || len(p.Canaries) == 0 {
		return errors.New("profile requires an API origin and search canaries")
	}
	for _, c := range p.Canaries {
		if !smokeIdentifier.MatchString(c.Repo) || strings.TrimSpace(c.Query) == "" {
			return errors.New("invalid search canary")
		}
	}
	if p.Metrics != "" || p.FreshnessRepo != "" {
		if !smokeURL(p.Metrics, false) || !smokeIdentifier.MatchString(p.FreshnessRepo) {
			return errors.New("freshness requires metrics URL and repo")
		}
	}
	if p.Public != "" || p.Issuer != "" || p.Scope != "" {
		if !smokeURL(p.Public, true) || !smokeURL(p.Issuer, false) || strings.TrimSpace(p.Scope) == "" {
			return errors.New("OAuth probe requires public origin, issuer and scope")
		}
	}
	if p.Site != "" || p.PublicationQuery != "" || p.RequireHomepage {
		if !smokeURL(p.Site, true) || strings.TrimSpace(p.PublicationQuery) == "" {
			return errors.New("publication requires site origin and query")
		}
	}
	if p.Document != nil && (!smokeIdentifier.MatchString(p.Document.Repo) || strings.TrimSpace(p.Document.Path) == "") {
		return errors.New("invalid document probe")
	}
	if p.TOC != nil {
		if !smokeIdentifier.MatchString(p.TOC.Repo) || strings.TrimSpace(p.TOC.Path) == "" || len(p.TOC.Headings) == 0 {
			return errors.New("invalid TOC probe")
		}
		for _, h := range p.TOC.Headings {
			if strings.TrimSpace(h) == "" {
				return errors.New("empty TOC heading")
			}
		}
	}
	if p.ScheduleOffset != nil && (*p.ScheduleOffset < 0 || *p.ScheduleOffset >= 30) {
		return errors.New("schedule offset must be 0 to 29 minutes")
	}
	return nil
}

func (p smokeProfile) loopback(port int) smokeProfile {
	p.API = fmt.Sprintf("http://127.0.0.1:%d", port)
	if p.FreshnessRepo != "" {
		p.Metrics = p.API + "/metrics"
	}
	return p
}
