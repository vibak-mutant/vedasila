package atlas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// FetchedModel holds all data fetched from Atlas API for conversion.
type FetchedModel struct {
	Overview *Overview
	// Top-level elements with full details (services, tools, products, externals, infra).
	Details []*ElementDetail
	// ContentHash is a hash of the rendered content for change detection.
	ContentHash string
}

// FetchModel fetches the full Atlas model: overview + details for each top-level element.
func FetchModel(ctx context.Context, client *Client) (*FetchedModel, error) {
	overview, err := client.GetOverview(ctx)
	if err != nil {
		slog.Error("atlas fetch failed", "stage", "overview", "error", err)
		return nil, fmt.Errorf("fetch overview: %w", err)
	}

	elements, err := client.ListElements(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list elements: %w", err)
	}
	// The two GETs may straddle an Atlas update. Never replace a good
	// generation with a truncated listing; the next poll retries both.
	if len(elements) == 0 || len(elements) != overview.TotalElements {
		err := fmt.Errorf("element count mismatch: overview %d, list %d", overview.TotalElements, len(elements))
		slog.Error("atlas fetch failed", "stage", "elements", "error", err)
		return nil, err
	}

	// Identify top-level elements worth fetching detail for.
	var topLevel []Element
	seen := make(map[string]bool, len(elements))
	children := make(map[string][]Element)
	for _, e := range elements {
		if e.ID == "" || seen[e.ID] {
			err := errors.New("missing or duplicate element ID")
			slog.Error("atlas fetch failed", "stage", "elements", "element_id", diagnosticID(e.ID), "error", err)
			return nil, err
		}
		seen[e.ID] = true
		// Atlas IDs are hierarchical. Older listings omit parentId.
		if dot := strings.LastIndexByte(e.ID, '.'); dot >= 0 {
			parent := e.ID[:dot]
			if e.ParentID != "" && e.ParentID != parent {
				err := errors.New("element parent does not match ID")
				slog.Error("atlas fetch failed", "stage", "elements", "element_id", diagnosticID(e.ID), "error", err)
				return nil, err
			}
			children[parent] = append(children[parent], e)
		}
		depth := strings.Count(e.ID, ".")
		switch {
		case depth == 0:
			continue
		case depth == 1 && e.Kind == "category":
			continue
		case depth == 1:
			topLevel = append(topLevel, e)
		case depth == 2:
			topLevel = append(topLevel, e)
		}
	}

	for parent := range children {
		if strings.Contains(parent, ".") && !seen[parent] {
			err := errors.New("missing parent element in listing")
			slog.Error("atlas fetch failed", "stage", "elements", "element_id", diagnosticID(parent), "error", err)
			return nil, err
		}
	}
	if len(topLevel) == 0 {
		err := errors.New("no indexable elements in Atlas model")
		slog.Error("atlas fetch failed", "stage", "elements", "error", err)
		return nil, err
	}
	slog.Info("fetching Atlas element details", "top_level_count", len(topLevel))

	// Fetch details in parallel with bounded concurrency.
	type fetchResult struct {
		detail *ElementDetail
		err    error
	}
	results := make([]fetchResult, len(topLevel))
	sem := make(chan struct{}, 5)
	var wg sync.WaitGroup
	for i, e := range topLevel {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			detail, err := client.GetElementDetail(ctx, id)
			<-sem
			results[i] = fetchResult{detail: detail, err: err}
		}(i, e.ID)
	}
	wg.Wait()

	// Any failed detail aborts the whole fetch. A model with holes would be
	// indexed as the new truth and wipe the missing elements from search until
	// the next good poll; failing keeps the previous index and the next poll
	// retries.
	details := make([]*ElementDetail, 0, len(topLevel))
	var errs []error
	for i, r := range results {
		if r.err == nil {
			r.err = validateListedMetadata(topLevel[i], r.detail.Element)
		}
		if r.err == nil {
			r.err = attachComponents(r.detail, children)
		}
		if r.err != nil {
			slog.Error("atlas fetch failed", "stage", "detail", "element_id", diagnosticID(topLevel[i].ID), "error", r.err)
			errs = append(errs, r.err) // already names the element id
			continue
		}
		details = append(details, r.detail)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("fetch element details: %d/%d failed: %w", len(errs), len(topLevel), errors.Join(errs...))
	}
	if err := validateRelationships(details, overview.TotalRelationships); err != nil {
		slog.Error("atlas fetch failed", "stage", "relationships", "error", err)
		return nil, err
	}

	normalizeModel(overview, details)
	contentHash := hashDocuments(convertToDocuments(overview, details))

	// Diagnostic log: if ContentHash flips between polls without a real
	// change, compare two consecutive lines — whichever counter shifts is
	// the suspect.
	var totalChildren, totalNested, totalOut, totalIn, totalDeployments int
	for _, d := range details {
		totalChildren += len(d.Children)
		totalNested += len(d.NestedComponents)
		totalOut += len(d.OutgoingRelationships)
		totalIn += len(d.IncomingRelationships)
		totalDeployments += len(d.Deployments)
	}
	slog.Info("atlas model hashed",
		"content_hash", contentHash,
		"details_count", len(details),
		"top_level_count", len(topLevel),
		"total_elements", overview.TotalElements,
		"total_relationships", overview.TotalRelationships,
		"total_children", totalChildren,
		"total_nested", totalNested,
		"total_outgoing", totalOut,
		"total_incoming", totalIn,
		"total_deployments", totalDeployments)

	return &FetchedModel{
		Overview:    overview,
		Details:     details,
		ContentHash: contentHash,
	}, nil
}

// Details may add metadata, but cannot drop or change what /elements
// declared. Compare a sorted copy to preserve both duplicates and the
// detail's original display order. Never log keys or values.
func validateListedMetadata(listed, detail Element) error {
	for key, want := range listed.Metadata {
		got, ok := detail.Metadata[key]
		if !ok || want.Text != got.Text || (want.List == nil) != (got.List == nil) ||
			!slices.Equal(slices.Sorted(slices.Values(want.List)), slices.Sorted(slices.Values(got.List))) {
			return fmt.Errorf("element %s: metadata mismatch between list and detail", diagnosticID(listed.ID))
		}
	}
	return nil
}

// Each detail contains exactly the direct children in /elements. Deeper
// components are only listed there and belong to their nearest indexed card.
func attachComponents(d *ElementDetail, children map[string][]Element) error {
	id := d.Element.ID
	expected := children[id]
	if len(d.Children) != len(expected) {
		return fmt.Errorf("element %s: child count mismatch: list %d, detail %d", diagnosticID(id), len(expected), len(d.Children))
	}
	missing := make(map[string]Element, len(expected))
	for _, child := range expected {
		missing[child.ID] = child
	}
	for _, child := range d.Children {
		listed, ok := missing[child.ID]
		if !ok || child.ParentID != "" && child.ParentID != id {
			return fmt.Errorf("element %s: unexpected or duplicate child", diagnosticID(id))
		}
		if err := validateListedMetadata(listed, child); err != nil {
			return err
		}
		delete(missing, child.ID)
		// At depth two the child has its own card, which owns its subtree.
		if strings.Count(child.ID, ".") > 2 {
			d.NestedComponents = append(d.NestedComponents, children[child.ID]...)
		}
	}
	for i := 0; i < len(d.NestedComponents); i++ {
		d.NestedComponents = append(d.NestedComponents, children[d.NestedComponents[i].ID]...)
	}
	return nil
}

// Atlas aggregates child relationships on the parent card. Count unique
// edges, not occurrences, and compare endpoints independently of the card ID.
func validateRelationships(details []*ElementDetail, total int) error {
	type edge struct {
		source, target     string
		onTarget, onSource bool
	}
	edges := make(map[string]edge)
	cards := make(map[string]bool, len(details))
	for _, d := range details {
		id := d.Element.ID
		cards[id] = true
		for i, group := range [][]Relationship{d.IncomingRelationships, d.OutgoingRelationships} {
			for _, r := range group {
				e := edges[r.ID]
				// Older responses omit the local endpoint.
				if i == 0 {
					if r.TargetID == "" {
						r.TargetID = id
					}
					e.onTarget = e.onTarget || r.TargetID == id
				} else {
					if r.SourceID == "" {
						r.SourceID = id
					}
					e.onSource = e.onSource || r.SourceID == id
				}
				if r.ID == "" || r.SourceID == "" || r.TargetID == "" {
					return fmt.Errorf("element %s: missing relationship ID or endpoint", diagnosticID(id))
				}
				if e.source != "" && (r.SourceID != e.source || r.TargetID != e.target) {
					return fmt.Errorf("element %s: inconsistent relationship endpoints", diagnosticID(id))
				}
				e.source, e.target = r.SourceID, r.TargetID
				edges[r.ID] = e
			}
		}
	}
	if len(edges) != total {
		return fmt.Errorf("relationship count mismatch: overview %d, details %d", total, len(edges))
	}
	for _, e := range edges {
		// An aggregate may include the edge on another card, but each
		// endpoint with its own card must also report its side of the edge.
		if cards[e.source] && !e.onSource {
			return fmt.Errorf("element %s: missing outgoing relationship", diagnosticID(e.source))
		}
		if cards[e.target] && !e.onTarget {
			return fmt.Errorf("element %s: missing incoming relationship", diagnosticID(e.target))
		}
	}
	return nil
}

// normalizeModel sorts everything the Atlas API returns in no guaranteed
// order, so that rendering — and therefore ContentHash and the chunk texts
// keyed by the embedding cache — depends only on the data.
func normalizeModel(o *Overview, details []*ElementDetail) {
	sort.Slice(o.ElementsByKind, func(i, j int) bool { return o.ElementsByKind[i].Kind < o.ElementsByKind[j].Kind })
	sort.Slice(o.Products, func(i, j int) bool { return o.Products[i].ID < o.Products[j].ID })
	sort.Slice(o.DeploymentClusters, func(i, j int) bool { return o.DeploymentClusters[i].ID < o.DeploymentClusters[j].ID })
	for _, c := range o.DeploymentClusters {
		sort.Slice(c.Namespaces, func(i, j int) bool { return c.Namespaces[i].ID < c.Namespaces[j].ID })
	}
	sort.Slice(details, func(i, j int) bool { return details[i].Element.ID < details[j].Element.ID })
	for _, d := range details {
		sort.Slice(d.Children, func(i, j int) bool { return d.Children[i].ID < d.Children[j].ID })
		sort.Slice(d.NestedComponents, func(i, j int) bool { return d.NestedComponents[i].ID < d.NestedComponents[j].ID })
		sort.Slice(d.OutgoingRelationships, func(i, j int) bool { return d.OutgoingRelationships[i].ID < d.OutgoingRelationships[j].ID })
		sort.Slice(d.IncomingRelationships, func(i, j int) bool { return d.IncomingRelationships[i].ID < d.IncomingRelationships[j].ID })
		sort.Slice(d.Deployments, func(i, j int) bool { return d.Deployments[i].ID < d.Deployments[j].ID })
	}
}

// hashDocuments hashes exactly what gets indexed: every document's path and
// text, in path order. Any change visible in search changes the hash, and
// nothing else does. Fields are length-prefixed so that no two different
// document sets serialize to the same bytes.
func hashDocuments(docs []Document) string {
	sorted := append([]Document(nil), docs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	h := sha256.New()
	for _, d := range sorted {
		fmt.Fprintf(h, "%d:%s%d:%s", len(d.Path), d.Path, len(d.Text), d.Text)
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

// sortedLinks returns a copy of links in a stable order (URL, then label):
// the API does not guarantee one, and an order flip alone must not change
// the rendered text or ContentHash.
func sortedLinks(links []Link) []Link {
	out := append([]Link(nil), links...)
	for i, link := range out {
		out[i].URL = publicMetadataValue(link.URL)
		// Preserve prose such as "Supports Bearer auth", but inspect complete
		// labels for assignments and authorization headers before splitting.
		if link.Label == link.URL {
			out[i].Label = out[i].URL
		} else if labelBearer.MatchString(link.Label) || containsAssignedOrBasicCredential(link.Label) {
			out[i].Label = "***"
		} else {
			out[i].Label = redactSensitiveURLs(link.Label)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].URL != out[j].URL {
			return out[i].URL < out[j].URL
		}
		return out[i].Label < out[j].Label
	})
	return out
}

// ConvertToDocuments converts a fetched Atlas model into text documents for indexing.
func ConvertToDocuments(model *FetchedModel) []Document {
	return convertToDocuments(model.Overview, model.Details)
}

func convertToDocuments(overview *Overview, details []*ElementDetail) []Document {
	var docs []Document

	// Enriched overview with service/external summaries from details.
	docs = append(docs, Document{
		Path:     "overview.md",
		Filename: "overview.md",
		Text:     renderOverview(overview, details),
	})

	// Separate summary documents for broad queries.
	if svcDoc := renderServicesSummary(details); svcDoc != "" {
		docs = append(docs, Document{
			Path:     "services-summary.md",
			Filename: "services-summary.md",
			Text:     svcDoc,
		})
	}
	if extDoc := renderExternalsSummary(details); extDoc != "" {
		docs = append(docs, Document{
			Path:     "externals-summary.md",
			Filename: "externals-summary.md",
			Text:     extDoc,
		})
	}
	if deplDoc := renderDeploymentsSummary(details); deplDoc != "" {
		docs = append(docs, Document{
			Path:     "deployments-summary.md",
			Filename: "deployments-summary.md",
			Text:     deplDoc,
		})
	}

	// One document per top-level element.
	for _, detail := range details {
		path := "elements/" + detail.Element.ID + ".md"
		docs = append(docs, Document{
			Path:     path,
			Filename: detail.Element.ID + ".md",
			Text:     renderElementDetail(detail),
		})
	}

	return docs
}

// Document is a text document ready for chunking and embedding.
type Document struct {
	Path     string
	Filename string
	Text     string
}

func renderOverview(o *Overview, details []*ElementDetail) string {
	var b strings.Builder
	b.WriteString("# Atlas Architecture Overview\n\n")
	b.WriteString("Architecture overview covering products, services, infrastructure, external systems and deployments.\n\n")
	b.WriteString(fmt.Sprintf("Project: %s\n", o.ProjectTitle))
	b.WriteString(fmt.Sprintf("Total elements: %d, relationships: %d\n\n", o.TotalElements, o.TotalRelationships))

	b.WriteString("## Elements by kind\n\n")
	for _, k := range o.ElementsByKind {
		b.WriteString(fmt.Sprintf("- %s: %d\n", k.Kind, k.Count))
	}

	if len(o.Products) > 0 {
		b.WriteString("\n## Products\n\n")
		for _, p := range o.Products {
			b.WriteString(fmt.Sprintf("### %s\n", p.Title))
			if p.Description != "" {
				b.WriteString(p.Description + "\n")
			}
			if p.Visibility != "" {
				b.WriteString(fmt.Sprintf("Visibility: %s\n", p.Visibility))
			}
			b.WriteString(fmt.Sprintf("Services: %d\n\n", p.ServiceCount))
		}
	}

	// List all services from details for broad "what services exist" queries.
	var services []string
	var externals []string
	for _, d := range details {
		switch d.Element.Kind {
		case "service", "api", "bot", "worker", "webapp", "exporter", "tool":
			desc := d.Element.Title
			if d.Element.Description != "" {
				desc += " — " + d.Element.Description
			}
			services = append(services, desc)
		case "external":
			desc := d.Element.Title
			if d.Element.Description != "" {
				desc += " — " + d.Element.Description
			}
			externals = append(externals, desc)
		}
	}
	if len(services) > 0 {
		b.WriteString("## All services and tools\n\n")
		for _, s := range services {
			b.WriteString("- " + s + "\n")
		}
		b.WriteString("\n")
	}
	if len(externals) > 0 {
		b.WriteString("## External systems\n\n")
		for _, e := range externals {
			b.WriteString("- " + e + "\n")
		}
		b.WriteString("\n")
	}

	if len(o.DeploymentClusters) > 0 {
		b.WriteString("## Deployment zones\n\n")
		for _, c := range o.DeploymentClusters {
			title := c.Title
			if c.Kind != "" {
				title += " (" + c.Kind + ")"
			}
			b.WriteString(fmt.Sprintf("### %s\n", title))
			for _, ns := range c.Namespaces {
				if ns.InstanceCount > 0 {
					b.WriteString(fmt.Sprintf("- %s: %d instances\n", ns.Title, ns.InstanceCount))
				} else {
					b.WriteString(fmt.Sprintf("- %s\n", ns.Title))
				}
			}
			b.WriteString("\n")
		}
	}

	return b.String()
}

// renderServicesSummary creates a dedicated document listing all services with components.
func renderServicesSummary(details []*ElementDetail) string {
	var b strings.Builder
	b.WriteString("# All services\n\n")
	b.WriteString("Services, components and technologies in the Atlas architecture model.\n\n")

	count := 0
	for _, d := range details {
		e := d.Element
		switch e.Kind {
		case "service", "api", "bot", "worker", "webapp", "exporter", "tool":
		default:
			continue
		}
		count++
		b.WriteString(fmt.Sprintf("## %s (%s)\n", e.Title, e.Kind))
		if e.Description != "" {
			b.WriteString(e.Description + "\n")
		}
		if e.Technology != "" {
			b.WriteString(fmt.Sprintf("Technology: %s\n", e.Technology))
		}
		if len(d.Children) > 0 {
			b.WriteString("Components: ")
			names := make([]string, 0, len(d.Children))
			for _, c := range d.Children {
				name := c.Title
				if c.Kind != "" {
					name += " (" + c.Kind + ")"
				}
				names = append(names, name)
			}
			b.WriteString(strings.Join(names, ", ") + "\n")
		}
		b.WriteString("\n")
	}

	if count == 0 {
		return ""
	}
	return b.String()
}

// renderExternalsSummary creates a dedicated document about external systems.
func renderExternalsSummary(details []*ElementDetail) string {
	var b strings.Builder
	b.WriteString("# External systems\n\n")
	b.WriteString("External systems and services managed by other organizations.\n\n")

	count := 0
	for _, d := range details {
		if d.Element.Kind != "external" {
			continue
		}
		count++
		b.WriteString(fmt.Sprintf("## %s\n", d.Element.Title))
		if d.Element.Description != "" {
			b.WriteString(d.Element.Description + "\n")
		}
		for _, l := range sortedLinks(d.Element.Links) {
			label := l.Label
			if label == "" {
				label = "Link"
			}
			b.WriteString(fmt.Sprintf("- [%s](%s)\n", label, l.URL))
		}
		b.WriteString("\n")
	}

	if count == 0 {
		return ""
	}
	return b.String()
}

// renderDeploymentsSummary creates a document with all deployment info across services.
func renderDeploymentsSummary(details []*ElementDetail) string {
	var b strings.Builder
	b.WriteString("# Service deployments\n\n")
	b.WriteString("Deployment details include Kubernetes namespaces, deployment names, Loki labels, Prometheus jobs, ingress URLs and Vault paths.\n\n")

	count := 0
	for _, d := range details {
		if len(d.Deployments) == 0 {
			continue
		}
		count++
		b.WriteString(fmt.Sprintf("## %s\n\n", d.Element.Title))
		for _, dep := range d.Deployments {
			title := dep.Title
			if title == "" {
				title = dep.ID
			}
			b.WriteString(fmt.Sprintf("### %s\n", title))
			if dep.LogicalElementTitle != "" {
				b.WriteString(fmt.Sprintf("Component: %s\n", dep.LogicalElementTitle))
			}
			renderMetadata(&b, dep.Metadata)
			b.WriteString("\n")
		}
	}

	if count == 0 {
		return ""
	}
	return b.String()
}

func renderElementDetail(d *ElementDetail) string {
	e := d.Element
	var b strings.Builder

	b.WriteString(fmt.Sprintf("# %s (%s)\n\n", e.Title, e.Kind))
	b.WriteString(fmt.Sprintf("ID: %s\n", e.ID))
	if e.Description != "" {
		b.WriteString(e.Description + "\n")
	}
	if e.Technology != "" {
		b.WriteString(fmt.Sprintf("Technology: %s\n", e.Technology))
	}
	if len(e.Tags) > 0 {
		// The API returns tags in no stable order; sort a copy so the text
		// (and its embedding cache key) only changes when the tags do.
		tags := append([]string(nil), e.Tags...)
		sort.Strings(tags)
		b.WriteString(fmt.Sprintf("Tags: %s\n", strings.Join(tags, ", ")))
	}
	for _, l := range sortedLinks(e.Links) {
		label := l.Label
		if label == "" {
			label = "Link"
		}
		b.WriteString(fmt.Sprintf("- [%s](%s)\n", label, l.URL))
	}
	if e.ParentID != "" {
		b.WriteString(fmt.Sprintf("Parent: %s (%s)\n", e.ParentTitle, e.ParentID))
	}
	renderMetadata(&b, e.Metadata)
	b.WriteString("\n")

	writeComponents := func(title string, components []Element, nested bool) {
		if len(components) == 0 {
			return
		}
		fmt.Fprintf(&b, "## %s\n\n", title)
		for _, child := range components {
			b.WriteString(fmt.Sprintf("### %s (%s)\n", child.Title, child.Kind))
			if nested {
				fmt.Fprintf(&b, "ID: %s\n", child.ID)
				if len(child.Tags) > 0 {
					fmt.Fprintf(&b, "Tags: %s\n", strings.Join(slices.Sorted(slices.Values(child.Tags)), ", "))
				}
			}
			if child.Description != "" {
				b.WriteString(child.Description + "\n")
			}
			if child.Technology != "" {
				b.WriteString(fmt.Sprintf("Technology: %s\n", child.Technology))
			}
			for _, l := range sortedLinks(child.Links) {
				label := l.Label
				if label == "" {
					label = "Link"
				}
				b.WriteString(fmt.Sprintf("- [%s](%s)\n", label, l.URL))
			}
			renderMetadata(&b, child.Metadata)
			b.WriteString("\n")
		}
	}
	writeComponents("Components", d.Children, false)
	writeComponents("Nested components", d.NestedComponents, true)

	if len(d.OutgoingRelationships) > 0 {
		b.WriteString("## Dependencies (outgoing)\n\n")
		for _, r := range d.OutgoingRelationships {
			line := fmt.Sprintf("- → %s", r.TargetTitle)
			if r.Title != "" {
				line += ": " + r.Title
			}
			if r.Technology != "" {
				line += " (" + r.Technology + ")"
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	if len(d.IncomingRelationships) > 0 {
		b.WriteString("## Consumers (incoming)\n\n")
		for _, r := range d.IncomingRelationships {
			line := fmt.Sprintf("- ← %s", r.SourceTitle)
			if r.Title != "" {
				line += ": " + r.Title
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}

	if len(d.Deployments) > 0 {
		b.WriteString("## Deployments\n\n")
		for _, dep := range d.Deployments {
			title := dep.Title
			if title == "" {
				title = dep.ID
			}
			b.WriteString(fmt.Sprintf("### %s\n", title))
			if dep.LogicalElementTitle != "" {
				b.WriteString(fmt.Sprintf("Component: %s\n", dep.LogicalElementTitle))
			}
			renderMetadata(&b, dep.Metadata)
			b.WriteString("\n")
		}
	}

	return b.String()
}

// Keep legacy scalar lines readable. Quote list items individually, and
// escape scalars that could otherwise impersonate a list or another line.
// The rendered text is also the input to ContentHash.
func renderMetadata(b *strings.Builder, metadata map[string]MetadataValue) {
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		v := metadata[key]
		label := key
		if strings.ContainsAny(key, ":\r\n\"") {
			label = strconv.Quote(key)
		}
		fmt.Fprintf(b, "- %s: ", label)
		switch {
		case sensitiveMetadataKey(key):
			b.WriteString("***")
		case v.List != nil:
			b.WriteByte('[')
			for i, item := range v.List {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(strconv.Quote(publicMetadataValue(item)))
			}
			b.WriteByte(']')
		default:
			s := publicMetadataValue(v.Text)
			if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "\"") || strings.ContainsAny(s, "\r\n") {
				s = strconv.Quote(s)
			}
			b.WriteString(s)
		}
		b.WriteByte('\n')
	}
}

var (
	metadataKeySeparators = regexp.MustCompile(`[^a-z0-9]+`)
	camelCaseBoundary     = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	acronymBoundary       = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	// An encoding can follow an abbreviation without a case boundary
	// (dbPWB64). Match the whole segment so PWM remains public.
	shortCredentialKey = regexp.MustCompile(`(?:^|[^a-z0-9])(?:keys?|(?:pass|pw|psw|pwd|pswd)(?:b(?:ase)?64(?:url)?|hex|pem)?)(?:$|[^a-z0-9])`)
)

func sensitiveMetadataKey(key string) bool {
	// Split both signingKeyPEM and SSHKeyData before matching key segments.
	words := camelCaseBoundary.ReplaceAllString(key, "${1}_${2}")
	lower := strings.ToLower(acronymBoundary.ReplaceAllString(words, "${1}_${2}"))
	switch lower {
	case "primary_key_column", "primary_key_columns", "foreign_key_column", "foreign_key_columns":
		return false
	}
	if shortCredentialKey.MatchString(lower) {
		return true
	}
	compact := metadataKeySeparators.ReplaceAllString(lower, "")
	for _, pattern := range []string{"password", "passwd", "passphrase", "passcode", "secret", "token", "credential",
		"authorization", "apikey", "privatekey", "accesskey", "signingkey", "encryptionkey", "connectionstring", "signature"} {
		if strings.Contains(compact, pattern) {
			return true
		}
	}
	return strings.HasSuffix(compact, "dsn") || strings.HasSuffix(compact, "pwd") || strings.HasSuffix(compact, "pswd")
}

// Credentials can also be embedded in an otherwise ordinary metadata value,
// a libpq keyword/value DSN or a stringified configuration object.
var (
	// Include bracketed and quoted selectors such as db["auth"][pwd]=...
	assignedKey        = regexp.MustCompile(`(?i)([a-z0-9_./-]+(?:\s*\[\s*["']?[a-z0-9_./-]*["']?\s*\])*)["']?\s*\]?\s*[:=]`)
	embeddedCredential = regexp.MustCompile(`(?i)(?:\bbearer\s+\S+|[a-z][a-z0-9+.-]*://[^/\s]*@)`)
	basicCredential    = regexp.MustCompile(`(?i)\bbasic\s+([a-z0-9+/]+=*)`)
	labelBearer        = regexp.MustCompile(`(?i)^\s*bearer\s+\S+`)
)

func containsCredential(value string) bool {
	return embeddedCredential.MatchString(value) || containsAssignedOrBasicCredential(value)
}

func containsAssignedOrBasicCredential(value string) bool {
	for _, match := range assignedKey.FindAllStringSubmatch(value, -1) {
		if sensitiveMetadataKey(match[1]) {
			return true
		}
	}
	// "basic routing" is ordinary prose. HTTP Basic carries a base64-encoded
	// user:password pair, with or without padding.
	for _, match := range basicCredential.FindAllStringSubmatch(value, -1) {
		raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(match[1], "="))
		if err == nil && bytes.ContainsRune(raw, ':') {
			return true
		}
	}
	return false
}

// A vault_path is a reference, not a credential. Keep ordinary paths and
// ingress URLs, but never render URL credentials or secret query parameters.
func publicMetadataValue(s string) string {
	if containsCredential(s) {
		return "***"
	}
	return redactSensitiveURLs(s)
}

func redactSensitiveURLs(s string) string {
	// A metadata item can be prose containing a URL. Parsing the entire
	// sentence as a URL would discard ordinary text such as "See https://...".
	for _, field := range strings.Fields(s) {
		if sensitiveURL(field) {
			return "***"
		}
	}
	return s
}

// A broken escape in an encoded key or assignment must not expose its
// value. A literal percent sign in ordinary text (load=80%) is harmless.
var encodedAssignment = regexp.MustCompile(`(?i)%3[ad]|%[a-f0-9]{2}[^=:]*[:=]`)
var pathEscape = regexp.MustCompile(`%[^%]{0,2}`)

func sensitiveURL(value string) bool {
	if !strings.ContainsAny(value, "/;?#%=") {
		return false
	}
	if containsCredential(value) {
		return true
	}
	// Parse decodes the path and fragment. Always decode the query via
	// ParseQuery, even without '=' or escapes: '+' represents a space.
	u, err := url.Parse(value)
	if err != nil {
		// A slash alone can separate units (5%/hour). Keep malformed
		// network URLs and assignments private without hiding ordinary prose.
		networkURL := strings.Contains(value, "://") || strings.HasPrefix(value, "//")
		param := strings.IndexAny(value, ";?#")
		if networkURL || encodedAssignment.MatchString(value) || param >= 0 && param+1 < len(value) {
			return true
		}
		// Parse rejects the entire path after one bad escape. For inspection
		// only, decode intact bytes and treat a broken escape as a boundary.
		for segment := range strings.SplitSeq(value, "/") {
			decoded := pathEscape.ReplaceAllStringFunc(segment, func(escape string) string {
				text, err := url.PathUnescape(escape)
				if err != nil {
					return " "
				}
				return text
			})
			if decoded != segment && containsCredential(decoded) {
				return true
			}
		}
		return false
	}
	if u.User != nil || containsCredential(u.Path) || containsCredential(u.Fragment) {
		return true
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	for k, values := range query {
		// ParseQuery decodes keys, but only splits assignments at '='.
		if sensitiveMetadataKey(k) || containsCredential(k) {
			return true
		}
		for _, v := range values {
			if containsCredential(v) {
				return true
			}
		}
	}
	return false
}
