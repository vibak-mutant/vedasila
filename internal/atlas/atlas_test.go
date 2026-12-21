package atlas

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newTestClient(srv *httptest.Server) *Client {
	c := New(srv.URL+"/", "test-key")
	c.retryBase = 0
	return c
}

func TestClientRetryPolicy(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantCalls int32
		wantErr   bool
	}{
		{name: "503 retried", status: http.StatusServiceUnavailable, wantCalls: 2},
		{name: "502 retried", status: http.StatusBadGateway, wantCalls: 2},
		{name: "429 retried", status: http.StatusTooManyRequests, wantCalls: 2},
		{name: "401 not retried", status: http.StatusUnauthorized, wantCalls: 1, wantErr: true},
		{name: "404 not retried", status: http.StatusNotFound, wantCalls: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					http.Error(w, "nope", tt.status)
					return
				}
				_ = json.NewEncoder(w).Encode(Overview{ProjectTitle: "p"})
			}))
			defer srv.Close()

			o, err := newTestClient(srv).GetOverview(context.Background())
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if !strings.Contains(err.Error(), "/api/v1/overview") {
					t.Errorf("error does not name the endpoint: %v", err)
				}
				return
			}
			if err != nil || o.ProjectTitle != "p" {
				t.Fatalf("GetOverview = %+v, %v", o, err)
			}
		})
	}
}

func TestClientGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := newTestClient(srv).GetElementDetail(context.Background(), "org.svc")
	if err == nil {
		t.Fatal("expected error")
	}
	if got := calls.Load(); got != maxAttempts {
		t.Errorf("calls = %d, want %d", got, maxAttempts)
	}
	if !strings.Contains(err.Error(), "org.svc") {
		t.Errorf("error does not name the element: %v", err)
	}
}

func TestClientNormalizesBaseURLAndSendsKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/elements" {
			t.Errorf("path = %q, want /api/v1/elements", r.URL.Path)
		}
		if got := r.Header.Get("X-Api-Key"); got != "test-key" {
			t.Errorf("X-Api-Key = %q", got)
		}
		_ = json.NewEncoder(w).Encode([]Element{})
	}))
	defer srv.Close()

	if _, err := newTestClient(srv).ListElements(context.Background(), ""); err != nil {
		t.Fatalf("ListElements: %v", err)
	}
}

// fakeAtlas serves a small model; details can be mutated between polls.
type fakeAtlas struct {
	mu       sync.Mutex
	overview Overview
	elements []Element
	details  map[string]ElementDetail
	failID   string
}

func (f *fakeAtlas) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/v1/overview":
		_ = json.NewEncoder(w).Encode(f.overview)
	case r.URL.Path == "/api/v1/elements":
		_ = json.NewEncoder(w).Encode(f.elements)
	case strings.HasPrefix(r.URL.Path, "/api/v1/elements/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/elements/")
		if id == f.failID {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(f.details[id])
	default:
		http.NotFound(w, r)
	}
}

func newFakeAtlas() *fakeAtlas {
	svc := Element{ID: "org.catalog", Kind: "service", Title: "catalog", Tags: []string{"go", "search", "mcp"}}
	ext := Element{ID: "org.keycloak", Kind: "external", Title: "Keycloak"}
	return &fakeAtlas{
		overview: Overview{ProjectTitle: "workshop", TotalElements: 3},
		elements: []Element{{ID: "org", Kind: "system"}, svc, ext},
		details: map[string]ElementDetail{
			"org.catalog": {
				Element: svc,
				Deployments: []Deployment{{
					ID: "prod.catalog", Title: "catalog",
					Metadata: map[string]MetadataValue{"namespace": {Text: "workshop"}, "ingress": {Text: "https://docs.example.org"}},
				}},
			},
			"org.keycloak": {Element: ext},
		},
	}
}

func fetch(t *testing.T, fa *fakeAtlas) *FetchedModel {
	t.Helper()
	srv := httptest.NewServer(fa)
	defer srv.Close()
	m, err := FetchModel(context.Background(), newTestClient(srv))
	if err != nil {
		t.Fatalf("FetchModel: %v", err)
	}
	return m
}

func TestContentHashCoversDeploymentMetadata(t *testing.T) {
	fa := newFakeAtlas()
	before := fetch(t, fa).ContentHash

	fa.mu.Lock()
	d := fa.details["org.catalog"]
	d.Deployments[0].Metadata["namespace"] = MetadataValue{Text: "workshop-new"}
	fa.details["org.catalog"] = d
	fa.mu.Unlock()

	after := fetch(t, fa).ContentHash
	if before == after {
		t.Errorf("hash unchanged after deployment namespace change: %s", before)
	}
}

func TestContentHashIgnoresTagOrder(t *testing.T) {
	fa := newFakeAtlas()
	m1 := fetch(t, fa)

	fa.mu.Lock()
	d := fa.details["org.catalog"]
	d.Element.Tags = []string{"mcp", "go", "search"}
	fa.details["org.catalog"] = d
	fa.elements[0], fa.elements[2] = fa.elements[2], fa.elements[0]
	fa.mu.Unlock()

	m2 := fetch(t, fa)
	if m1.ContentHash != m2.ContentHash {
		t.Errorf("hash differs for the same data in a different order: %s vs %s", m1.ContentHash, m2.ContentHash)
	}
	text := func(m *FetchedModel) string {
		for _, doc := range ConvertToDocuments(m) {
			if doc.Path == "elements/org.catalog.md" {
				return doc.Text
			}
		}
		t.Fatal("element document missing")
		return ""
	}
	if text(m1) != text(m2) {
		t.Error("rendered element text depends on tag order")
	}
	if !strings.Contains(text(m1), "Tags: go, mcp, search") {
		t.Errorf("tags not rendered sorted:\n%s", text(m1))
	}
}

func TestFetchModelFailsOnAnyDetailError(t *testing.T) {
	fa := newFakeAtlas()
	fa.failID = "org.keycloak"
	srv := httptest.NewServer(fa)
	defer srv.Close()

	_, err := FetchModel(context.Background(), newTestClient(srv))
	if err == nil {
		t.Fatal("expected error when one element detail fails")
	}
	if !strings.Contains(err.Error(), "org.keycloak") {
		t.Errorf("error does not name the failed element: %v", err)
	}
}

func TestContentHashIgnoresLinkOrder(t *testing.T) {
	links := []Link{{URL: "https://git.example.org/demo/catalog", Label: "repo"}, {URL: "https://docs.example.org", Label: "docs"}}
	child := Element{ID: "org.catalog.api", Kind: "api", Title: "api", Links: links}
	ext := func(l []Link) Element {
		return Element{ID: "org.keycloak", Kind: "external", Title: "Keycloak", Links: l}
	}
	setLinks := func(fa *fakeAtlas, l []Link) {
		fa.mu.Lock()
		defer fa.mu.Unlock()
		d := fa.details["org.catalog"]
		d.Element.Links = l
		c := child
		c.Links = l
		d.Children = []Element{c}
		fa.details["org.catalog"] = d
		fa.details[c.ID] = ElementDetail{Element: c}
		fa.details["org.keycloak"] = ElementDetail{Element: ext(l)}
	}

	fa := newFakeAtlas()
	fa.elements = append(fa.elements, child)
	fa.overview.TotalElements++
	setLinks(fa, links)
	m1 := fetch(t, fa)
	setLinks(fa, []Link{links[1], links[0]})
	m2 := fetch(t, fa)
	if m1.ContentHash != m2.ContentHash {
		t.Errorf("hash differs for the same links in a different order: %s vs %s", m1.ContentHash, m2.ContentHash)
	}

	// A real link change still changes the hash.
	setLinks(fa, []Link{links[0], {URL: "https://docs.example.org/new", Label: "docs"}})
	if m3 := fetch(t, fa); m3.ContentHash == m1.ContentHash {
		t.Error("hash unchanged after a link URL change")
	}
}
