package atlas

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Use the actual Atlas wire format, independently of the client's Go types.
func fetchMetadata(t *testing.T, logical, deployment string) *FetchedModel {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/overview", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"totalElements":5,"totalRelationships":1}`)
	})
	mux.HandleFunc("/api/v1/elements", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `[{"id":"org"},{"id":"org.services","kind":"category"},
			{"id":"org.services.tasks","metadata":%s},{"id":"org.services.tasks.api"},{"id":"org.mail"}]`, logical)
	})
	mux.HandleFunc("/api/v1/elements/org.services.tasks", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"element":{"id":"org.services.tasks","kind":"service","title":"Tasks","metadata":%s},
			"outgoingRelationships":[{"id":"rel","targetId":"org.mail","targetTitle":"Mail"}],
			"deployments":[{"id":"prod.tasks","metadata":%s}],
			"children":[{"id":"org.services.tasks.api","title":"API","metadata":{"ports":["web","metrics"]}}]}`, logical, deployment)
	})
	mux.HandleFunc("/api/v1/elements/org.mail", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"element":{"id":"org.mail","kind":"external","title":"Mail","metadata":{}},
			"incomingRelationships":[{"id":"rel","sourceId":"org.services.tasks","sourceTitle":"Tasks"}]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	m, err := FetchModel(t.Context(), newTestClient(srv))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAtlasDeploymentArray(t *testing.T) {
	m := fetchMetadata(t, `{}`, `{"ingress":["a","b"],"vault_path":["path/one","path/two"],"k8s_statefulset":[]}`)
	if len(m.Details) != 2 {
		t.Fatalf("want both cards, got %d", len(m.Details))
	}
}

func TestAtlasMetadataPreservesModel(t *testing.T) {
	m := fetchMetadata(t, `{"owner":"platform","aliases":["task-ui","task-cli"],"empty":"","none":[]}`,
		`{"namespace":"prod","ingress":["https://ui.example","https://api.example"],
		  "vault_path":["example/db","example/api"],"k8s_statefulset":["db-0","db-1"],"empty":"","none":[]}`)
	if m.Overview.TotalElements != 5 || m.Overview.TotalRelationships != 1 || len(m.Details) != 2 {
		t.Fatal("incomplete model")
	}
	mail, tasks := m.Details[0], m.Details[1]
	if mail.Element.ID != "org.mail" || tasks.Element.ID != "org.services.tasks" ||
		len(tasks.Children) != 1 || tasks.Children[0].ID != "org.services.tasks.api" ||
		len(tasks.Deployments) != 1 || tasks.Deployments[0].ID != "prod.tasks" ||
		len(mail.IncomingRelationships) != 1 || mail.IncomingRelationships[0].SourceID != tasks.Element.ID ||
		len(tasks.OutgoingRelationships) != 1 || tasks.OutgoingRelationships[0].TargetID != mail.Element.ID {
		t.Fatal("missing or incorrect element, child, deployment or relationship")
	}
	docs := make(map[string]string)
	for _, d := range ConvertToDocuments(m) {
		docs[d.Path] = d.Text
	}
	for _, path := range []string{"overview.md", "services-summary.md", "externals-summary.md",
		"deployments-summary.md", "elements/org.mail.md", "elements/org.services.tasks.md"} {
		if docs[path] == "" {
			t.Errorf("missing %s", path)
		}
	}
	card := docs["elements/org.services.tasks.md"]
	for _, s := range []string{"- owner: platform\n", "task-ui", "task-cli", "web", "metrics", "→ Mail"} {
		if !strings.Contains(card, s) {
			t.Errorf("element missing %q", s)
		}
	}
	if !strings.Contains(docs["elements/org.mail.md"], "← Tasks") {
		t.Error("incoming relationship not rendered")
	}
	for _, doc := range []string{card, docs["deployments-summary.md"]} {
		for _, s := range []string{"- namespace: prod\n", "https://ui.example", "https://api.example",
			"example/db", "example/api", "db-0", "db-1", "- empty: ", "- none: []"} {
			if !strings.Contains(doc, s) {
				t.Errorf("deployment missing %q", s)
			}
		}
	}
}

func TestAtlasMetadataHash(t *testing.T) {
	const logical = `{"owner":"ops","alias":["one, two","three"]}`
	const deployment = `{"namespace":"prod","ingress":["a","b"]}`
	before := fetchMetadata(t, logical, deployment).ContentHash
	if other := fetchMetadata(t, `{"alias":["one, two","three"], "owner":"ops"}`, `{"ingress":["a","b"], "namespace":"prod"}`); other.ContentHash != before {
		t.Fatal("metadata key order changed hash")
	}
	for _, tc := range []struct{ name, element, dep string }{
		{"logical", `{"owner":"ops","alias":["one, two","four"]}`, deployment},
		{"deployment", logical, `{"namespace":"prod","ingress":["a","c"]}`},
		{"delimiter", `{"owner":"ops","alias":["one","two, three"]}`, deployment},
		{"literal list", logical, `{"namespace":"prod","ingress":"[\"a\", \"b\"]"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if fetchMetadata(t, tc.element, tc.dep).ContentHash == before {
				t.Error("different metadata produced the same hash")
			}
		})
	}
}

func TestAtlasMetadataCredentialHandling(t *testing.T) {
	m := fetchMetadata(t, `{"accessToken":"CANARY","connection_string":["CANARY"],"doc":"Bearer CANARY",
			"pwd":"CANARY","db/pass":["CANARY"],"db:pswd":"CANARY","passphrase":["CANARY"],
			"db.PWD":["CANARY"],"dbPass":"CANARY","api/keys":["CANARY"],"private key":"CANARY","key":["CANARY"],"keys":"CANARY",
			"dsn":"CANARY","config":"host=db user=svc password='CANARY'",
			"notes":["user=reader PASSWORD = CANARY","{\"password\":\"CANARY\"}","https://u:CANARY@example/",
				"send Bearer CANARY","db_pwd=CANARY","{\"api/key\":\"CANARY\"}","passphrase=CANARY","key=CANARY",
				"db[pwd]=CANARY","db['pwd'] = CANARY","db[\"password\"] = CANARY","db[auth][pwd]=CANARY",
				"db[ 'auth' ][ \"pwd\" ] = CANARY","db[pwd][0]=CANARY","db[password][value] = CANARY"]}`,
		`{"api-key":["CANARY"],"ingress":["https://example/?%74oken=CANARY","https://u:CANARY@example",
			"https://example/?%70wd=CANARY","https://example/#%61ccess_token=CANARY","//user:CANARY@example",
			"https://example/?next=https%3A%2F%2Fdb%2F%3Fpwd%3DCANARY",
			"https://example/?page=2&size=10"],"vault_path":["test/db","test/api"]}`)
	for _, doc := range ConvertToDocuments(m) {
		if strings.Contains(doc.Text, "CANARY") {
			t.Errorf("credentials leaked into %s", doc.Path)
		}
		if doc.Path == "deployments-summary.md" || doc.Path == "elements/org.services.tasks.md" {
			for _, value := range []string{"https://example/?page=2&size=10", "test/db", "test/api"} {
				if !strings.Contains(doc.Text, value) {
					t.Errorf("safe value %q dropped in %s", value, doc.Path)
				}
			}
		}
	}
}

func TestAtlasOrdinaryMetadataChangesHash(t *testing.T) {
	var hash string
	for _, value := range []string{"Uses basic routing", "Uses basic monitoring"} {
		m := fetchMetadata(t, fmt.Sprintf(`{"notes":["%s","Basic routing","Basic monitoring","See https://example/docs"]}`, value), `{}`)
		card := renderElementDetail(m.Details[1])
		for _, want := range []string{value, "Basic routing", "Basic monitoring", "See https://example/docs"} {
			if !strings.Contains(card, want) {
				t.Errorf("ordinary metadata %q masked", want)
			}
		}
		if m.ContentHash == hash {
			t.Error("ordinary metadata change ignored")
		}
		hash = m.ContentHash
	}
	if publicMetadataValue("Basic dXNlcjpwYXNz") != "***" {
		t.Error("Basic credentials exposed")
	}
}

func TestAtlasPublicKeyColumns(t *testing.T) {
	var before string
	for _, column := range []string{"tenant_id", "account_id"} {
		m := fetchMetadata(t, fmt.Sprintf(`{"primary_key_columns":["%s","entry_id"],"options":"db[pool][size]=4"}`, column), `{}`)
		card := renderElementDetail(m.Details[1])
		for _, want := range []string{column, "entry_id", "db[pool][size]=4"} {
			if !strings.Contains(card, want) {
				t.Errorf("ordinary field %q masked", want)
			}
		}
		if before == m.ContentHash {
			t.Error("change to primary key columns ignored by hash")
		}
		before = m.ContentHash
	}
}

func TestAtlasCredentialKeySegments(t *testing.T) {
	for _, key := range []string{
		"signing_key_pem", "key_name", "api/keys/count", "keys", "db.keys.primary",
		"keyName", "signingKeyPEM", "dbEncryptionKeysV2", "sshPrivateKeyPath", "SSHKeyData",
		"service.signingkeyid", "encryptionkeydata", "privatekeydata", "primary_key_columns_token",
		"dbPassB64", "dbPASSB64", "dbPwB64", "dbPWB64", "dbPswB64", "dbPSWB64",
		"dbPW", "dbPWB64URL", "dbPASSBASE64", "dbPSWHEX", "dbPWDB64",
	} {
		for _, value := range []MetadataValue{{Text: "CANARY"}, {List: []string{"CANARY"}}} {
			var out strings.Builder
			renderMetadata(&out, map[string]MetadataValue{key: value})
			if strings.Contains(out.String(), "CANARY") {
				t.Errorf("unmasked credential in %s", key)
			}
		}
	}
	for _, key := range []string{"primary_key_columns", "foreignKeyColumn", "monkey", "keyboard", "fanPWM", "fanPWMHz", "fanPWMFrequency"} {
		if sensitiveMetadataKey(key) {
			t.Errorf("ordinary field %q masked", key)
		}
	}
}

func TestAtlasPWMMetadataChangesHash(t *testing.T) {
	var previous string
	for _, frequency := range []string{"20000", "25000"} {
		m := fetchMetadata(t, fmt.Sprintf(`{"fanPWMFrequency":"%s","fanPWMHz":["min","max"]}`, frequency), `{}`)
		card := renderElementDetail(m.Details[1])
		if !strings.Contains(card, frequency) || !strings.Contains(card, `["min", "max"]`) || m.ContentHash == previous {
			t.Error("PWM metadata missing from card or hash")
		}
		previous = m.ContentHash
	}
}

func TestAtlasPublicPercentages(t *testing.T) {
	var previous string
	for _, value := range []string{"load=80%", "load=90%", "Growth 5%/h", "Growth 6%/h", "5%/hour", "6%/hour",
		"Growth%205%/h", "Growth%206%/h"} {
		model := fetchMetadata(t, fmt.Sprintf(`{"note":"%s","levels":["usage:75%%","Readiness 100%%?"]}`, value), `{}`)
		card := renderElementDetail(model.Details[1])
		for _, want := range []string{value, "usage:75%", "Readiness 100%?"} {
			if !strings.Contains(card, want) {
				t.Errorf("ordinary percentage %q lost from card", want)
			}
		}
		if previous == model.ContentHash {
			t.Error("percentage change ignored by content hash")
		}
		previous = model.ContentHash
	}
}

func TestAtlasMixedEscapes(t *testing.T) {
	for i, raw := range []string{
		"/guide/Bearer%20CANARY/%zz", "guide/%zz/Bearer%20CANARY", "help%20Bearer%20CANARY/%",
		"guide/%zz/%42%65%61%72%65%72%20CANARY/%GG", "guide/%/Bearer%09CANARY/%2",
		"guide/help%zz%20%42earer%20CANARY%zz", "guide/Bearer%20CANARY%zz",
		"guide/%zz%42earer%20CANARY", "guide/Bearer%zz%20CANARY",
		"guide/%GG/Basic%20dXNlcjpwYXNz/%", "/guide/Bearer%20CANARY",
	} {
		if publicMetadataValue(raw) != "***" || redactSensitiveURLs("See "+raw) != "***" {
			t.Errorf("case %d: encoded credential visible in metadata or link", i)
		}
	}
}

func TestAtlasSensitiveLinks(t *testing.T) {
	for i, raw := range []string{
		"https://example/doc;access_token=CANARY", "https://example/url;db[pwd]=CANARY",
		"https://example/path;%70wd=CANARY", "https://example/doc%3Baccess_token%3DCANARY",
		"https://example/?%70wd=CANARY", "https://example/#%74oken=CANARY",
		"https://user:CANARY@example/doc", "//user:CANARY@example/doc",
		"/relative/doc;db[pwd]=CANARY", "guide?%70wd=CANARY", "#access_token=CANARY",
		"guide#pwd:CANARY", "guide#%70wd%3ACANARY", "guide?pwd:CANARY", "guide?%70wd%3aCANARY",
		"guide;db[pwd]:CANARY", "guide;%64sn%3ACANARY", "guide?%64sn%3ACANARY",
		"guide/%70wd%3ACANARY", "guide%2F%70wd%3ACANARY", "guide%23pwd%3ACANARY",
		"pwd%3ACANARY/manual", "pwd%3DCANARY/manual", "%70wd%3ACANARY/manual", "%70%77%64:CANARY/manual",
		"%70wd%3dCANARY", "db%5Bpwd%5D%3aCANARY/manual", "dbPASSB64%3DCANARY/guide",
		"https://example/%zz?pwd=CANARY", "https://example/?%70wd=CANARY%zz", "pwd%3ACANARY/%zz",
		"guide?pwd+:CANARY", "guide?pwd+:+CANARY", "guide?pwd+=CANARY", "guide?%70wd%20:CANARY",
		"guide?view=full&db[pwd]+:+CANARY", "?auth+note&passphrase+:CANARY", "guide?dsn+:CANARY",
		"guide?token+:CANARY%zz", "guide%zz?pwd+:CANARY", "%70wd=CANARY%", "pwd=CANARY%",
		"https://example/%zz/CANARY", "//example/%zz/CANARY", "guide%zz?name=CANARY", "guide%zz#note:CANARY",
	} {
		d := &ElementDetail{Element: Element{
			ID:    "org.example",
			Links: []Link{{URL: raw, Label: raw}, {URL: "https://example/ok", Label: "See " + raw + " for details"}},
		}}
		if strings.Contains(renderElementDetail(d), "CANARY") {
			t.Errorf("case %d: credential visible in a link or its label", i)
		}
	}
}

func TestAtlasLinkRepeatingDestination(t *testing.T) {
	for _, raw := range []string{"guide#pwd:CANARY", "guide?%70wd%3ACANARY", "pwd=CANARY", "Bearer CANARY", "guide#topic", "https://example/ok"} {
		link := sortedLinks([]Link{{URL: raw, Label: raw}})[0]
		if link.URL != link.Label || strings.Contains(link.URL, "CANARY") {
			t.Error("repeated destination exposed or inconsistently redacted")
		}
	}
}

func TestAtlasPrivateLinkLabels(t *testing.T) {
	for _, label := range []string{"Authorization: Bearer CANARY", "See Authorization: Bearer CANARY", "Bearer CANARY", "Basic dXNlcjpwYXNz", "password = CANARY"} {
		link := sortedLinks([]Link{{URL: "https://example/ok", Label: label}})[0]
		if link.Label != "***" || link.URL != "https://example/ok" {
			t.Errorf("unexpected link after redaction: %+v", link)
		}
	}
}

func TestAtlasPublicLinkLabels(t *testing.T) {
	if publicMetadataValue("Readiness 100%?") != "Readiness 100%?" {
		t.Error("ordinary metadata misidentified as a URL")
	}
	var previous string
	for _, label := range []string{"Readiness 100%?", "Readiness 95%?", "Supports Bearer auth", "Basic routing",
		"Check at 10:00?", "See https://example/docs?page=2", "See guide#chapter:two", "See topic%3ANotes/manual",
		"load=80%", "load=90%", "Growth 5%/h", "Growth 6%/h", "5%/hour", "See guide?filter+by+owner", "See guide?section+:info"} {
		fa := hierarchyFixture()
		d := fa.details["org.mail"]
		d.Element.Links = []Link{{URL: "https://example/ok", Label: label}}
		fa.details[d.Element.ID] = d
		m := fetch(t, fa)
		if !strings.Contains(renderElementDetail(m.Details[0]), label) {
			t.Errorf("ordinary text %q lost", label)
		}
		if previous == m.ContentHash {
			t.Error("ordinary label change ignored by hash")
		}
		previous = m.ContentHash
	}
}

func hierarchyFixture() *fakeAtlas {
	tasks := Element{ID: "org.services.tasks", Title: "Tasks", Kind: "service"}
	mail := Element{ID: "org.mail", Title: "Mail", Kind: "external"}
	api := Element{ID: tasks.ID + ".api", Title: "API", ParentID: tasks.ID, Description: "See https://example/docs for details. Supports Bearer auth."}
	worker := Element{ID: api.ID + ".worker", Title: "Worker", ParentID: api.ID,
		Links: []Link{
			{URL: "https://example/?api_key=CANARY", Label: "https://example/?api_key=CANARY"},
			{URL: "https://example/?page=1", Label: "Supports Bearer auth"},
			{URL: "https://example/doc", Label: "See https://example/?%70wd=CANARY"},
			{URL: "https://example/docs", Label: "See https://example/guide"},
		},
		Metadata: map[string]MetadataValue{"owner": {Text: "team-alpha"}, "aliases": {List: []string{"worker-a", "worker-b"}}}}
	edge := Relationship{ID: "rel", SourceID: tasks.ID, TargetID: mail.ID}
	// Atlas also aggregates edges of nested components on their ancestor's card.
	nested := Relationship{ID: "nested", SourceID: worker.ID, TargetID: mail.ID}
	return &fakeAtlas{
		overview: Overview{TotalElements: 7, TotalRelationships: 2},
		elements: []Element{{ID: "org"}, {ID: "org.services", Kind: "category"}, tasks, mail, api, worker,
			{ID: api.ID + ".db", Title: "DB"}},
		details: map[string]ElementDetail{
			tasks.ID: {Element: tasks, Children: []Element{api}, OutgoingRelationships: []Relationship{edge, nested}},
			mail.ID:  {Element: mail, IncomingRelationships: []Relationship{nested, edge}},
		},
	}
}

func TestAtlasNestedComponents(t *testing.T) {
	fa := hierarchyFixture()
	model := fetch(t, fa)
	if len(model.Details) != 2 || len(model.Details[1].Children) != 1 {
		t.Fatal("nested elements changed the number of cards or direct children")
	}
	card := renderElementDetail(model.Details[1])
	if strings.Contains(card, "CANARY") {
		t.Error("nested link exposed a credential")
	}
	for _, want := range []string{"org.services.tasks.api.worker", "team-alpha", "worker-a", "worker-b", "DB", "https://example/?page=1",
		"[Supports Bearer auth](https://example/?page=1)", "See https://example/guide",
		"See https://example/docs for details. Supports Bearer auth."} {
		if !strings.Contains(card, want) {
			t.Errorf("missing nested value %q", want)
		}
	}
	fa.elements[5], fa.elements[6] = fa.elements[6], fa.elements[5]
	if fetch(t, fa).ContentHash != model.ContentHash {
		t.Fatal("nested listing order affected hash")
	}
	fa.elements[6].Metadata["owner"] = MetadataValue{Text: "team-beta"}
	next := fetch(t, fa)
	if next.ContentHash == model.ContentHash {
		t.Error("nested scalar ignored by hash")
	}
	fa.elements[6].Metadata["aliases"].List[1] = "worker-c"
	if fetch(t, fa).ContentHash == next.ContentHash {
		t.Error("nested list ignored by hash")
	}
}

func checkRejectedModel(t *testing.T, fa *fakeAtlas, reason string) {
	t.Helper()
	srv := httptest.NewServer(fa)
	defer srv.Close()
	model, err := FetchModel(t.Context(), newTestClient(srv))
	if model != nil || err == nil || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "CANARY") {
		t.Fatalf("expected safe rejection for %q", reason)
	}
}

func TestAtlasListingMetadata(t *testing.T) {
	for _, target := range []string{"own", "child"} {
		t.Run(target, func(t *testing.T) {
			fa := hierarchyFixture()
			task := fa.details["org.services.tasks"]
			listed, detail := &fa.elements[2], &task.Element
			if target == "child" {
				listed, detail = &fa.elements[4], &task.Children[0]
			}
			listed.Metadata = map[string]MetadataValue{
				"aliases": {List: []string{"abc", "abc", "def"}},
				"empty":   {List: []string{}},
				"owner":   {Text: "ops"},
			}
			detail.Metadata = map[string]MetadataValue{
				"aliases": {List: []string{"abc", "def", "abc"}},
				"empty":   {List: []string{}},
				"owner":   {Text: "ops"},
				"extra":   {Text: "detail-only"},
			}
			fa.details[task.Element.ID] = task
			model := fetch(t, fa)
			card := renderElementDetail(model.Details[1])
			if !strings.Contains(card, `["abc", "def", "abc"]`) || !strings.Contains(card, "detail-only") {
				t.Fatal("detail list order or additional metadata lost")
			}
			detail.Metadata["owner"] = MetadataValue{Text: "CANARY"}
			checkRejectedModel(t, fa, "metadata")
			detail.Metadata["owner"] = listed.Metadata["owner"]
			detail.Metadata["empty"] = MetadataValue{Text: ""}
			checkRejectedModel(t, fa, "metadata")
			detail.Metadata["empty"] = listed.Metadata["empty"]
			detail.Metadata["aliases"] = MetadataValue{List: []string{"abc", "def", "def"}}
			checkRejectedModel(t, fa, "metadata")
			delete(detail.Metadata, "aliases")
			checkRejectedModel(t, fa, "metadata")
		})
	}
}

func TestAtlasRelationshipCoverage(t *testing.T) {
	fa := hierarchyFixture()
	mail := fa.details["org.mail"]
	tasks := fa.details["org.services.tasks"]
	nested := mail.IncomingRelationships[0]
	mail.IncomingRelationships = mail.IncomingRelationships[1:]
	fa.details[mail.Element.ID] = mail
	checkRejectedModel(t, fa, "incoming")
	// An aggregate on another card cannot replace the endpoint's own entry.
	tasks.IncomingRelationships = []Relationship{nested}
	fa.details[tasks.Element.ID] = tasks
	checkRejectedModel(t, fa, "incoming")
	// Reverse the edge. Its target is a nested component with no card.
	nested.SourceID, nested.TargetID = nested.TargetID, nested.SourceID
	tasks.IncomingRelationships = []Relationship{nested}
	tasks.OutgoingRelationships = tasks.OutgoingRelationships[:1]
	fa.details[tasks.Element.ID] = tasks
	checkRejectedModel(t, fa, "outgoing")
	mail.OutgoingRelationships = []Relationship{nested}
	fa.details[mail.Element.ID] = mail
	fetch(t, fa)
}

func TestAtlasMissingParent(t *testing.T) {
	for _, index := range []int{1, 2, 4} {
		fa := hierarchyFixture()
		fa.elements = append(fa.elements[:index], fa.elements[index+1:]...)
		fa.overview.TotalElements--
		checkRejectedModel(t, fa, "missing parent")
	}
}

func TestFetchModelIncompleteDetails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ElementDetail)
	}{
		{"missing child", func(d *ElementDetail) { d.Children = nil }},
		{"unexpected child", func(d *ElementDetail) { d.Children[0].ID = "org.services.tasks.unknown" }},
		{"duplicate child", func(d *ElementDetail) { d.Children = append(d.Children, d.Children[0]) }},
		{"wrong parent", func(d *ElementDetail) { d.Children[0].ParentID = "org.mail" }},
		{"missing outgoing", func(d *ElementDetail) { d.OutgoingRelationships = nil }},
		{"conflicting pair", func(d *ElementDetail) { d.OutgoingRelationships[1].SourceID = "org.mail" }},
		{"empty relationship ID", func(d *ElementDetail) { d.OutgoingRelationships[0].ID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fa := hierarchyFixture()
			d := fa.details["org.services.tasks"]
			tc.change(&d)
			fa.details[d.Element.ID] = d
			checkRejectedModel(t, fa, "")
		})
	}
}

func TestAtlasRedirectDoesNotForwardCredentials(t *testing.T) {
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Store(true)
		fmt.Fprint(w, "{}")
	}))
	defer other.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/?token=CANARY", http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	_, err := newTestClient(first).GetOverview(t.Context())
	var status errStatus
	if !errors.As(err, &status) || status.status != http.StatusTemporaryRedirect || reached.Load() || strings.Contains(err.Error(), "CANARY") {
		t.Fatal("Atlas redirect followed or target exposed")
	}
}

func TestAtlasRejectsInvalidMetadata(t *testing.T) {
	for _, value := range []string{`42`, `true`, `null`, `{"CANARY":true}`, `["CANARY",null]`, `["CANARY",false]`, `[["CANARY"]]`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"element":{"id":"org.tasks"},"deployments":[{"metadata":{"ingress":%s}}]}`, value)
		}))
		_, err := newTestClient(srv).GetElementDetail(t.Context(), "org.tasks")
		srv.Close()
		if !errors.Is(err, errMetadata) || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("expected a safe metadata error for %s", value)
		}
	}
}

func TestAtlasErrorsOmitURLAndQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "CANARY", http.StatusUnauthorized)
	}))
	client := newTestClient(srv)
	defer srv.Close()
	if _, err := client.ListElements(t.Context(), "CANARY"); err == nil || strings.Contains(err.Error(), "CANARY") || strings.Contains(err.Error(), "?") {
		t.Fatal("query or HTTP body leaked")
	}
	srv.Close()
	// A transport error can include a full URL, even after a redirect.
	client.baseURL += "?token=CANARY"
	if _, err := client.GetOverview(t.Context()); err == nil || strings.Contains(err.Error(), "CANARY") || strings.Contains(err.Error(), "?") {
		t.Fatal("transport URL leaked")
	}
}
