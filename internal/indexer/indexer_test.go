package indexer

import (
	"strings"
	"testing"
)

func TestSplitByHeadings(t *testing.T) {
	t.Parallel()
	text := `# Title

Intro text.

## Section 1

Content 1.

### Subsection 1.1

Content 1.1.

## Section 2

Content 2.
`
	sections := splitByHeadings(text)
	// # Title + Intro (1), ## Section 1 (2), ### Subsection 1.1 (3), ## Section 2 (4)
	if len(sections) != 4 {
		t.Fatalf("expected 4 sections, got %d", len(sections))
	}
}

func TestSplitByHeadingsEmpty(t *testing.T) {
	t.Parallel()
	sections := splitByHeadings("")
	if len(sections) != 0 {
		t.Fatalf("expected 0 sections for empty text, got %d", len(sections))
	}
}

func TestSplitByHeadingsOnlyHeadings(t *testing.T) {
	t.Parallel()
	text := "## Heading 1\n## Heading 2\n## Heading 3\n"
	sections := splitByHeadings(text)
	if len(sections) != 3 {
		t.Fatalf("expected 3 sections for only-headings text, got %d", len(sections))
	}
}

func TestChunkText(t *testing.T) {
	t.Parallel()
	// Short text — single chunk.
	short := "Hello world"
	chunks := chunkText(short)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk for short text, got %d", len(chunks))
	}
	if chunks[0] != short {
		t.Errorf("expected %q, got %q", short, chunks[0])
	}

	// Long text — multiple chunks.
	long := strings.Repeat("word word word word word word word ", 300)
	chunks = chunkText(long)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for long text, got %d", len(chunks))
	}
}

func TestChunkTextUTF8(t *testing.T) {
	t.Parallel()
	// Verify that chunking preserves multibyte characters.
	text := strings.Repeat("Hello world! This is sample text for a UTF-8 test. Café. ", 200)
	chunks := chunkText(text)
	for i, ch := range chunks {
		// Every chunk must be valid UTF-8 — strings in Go are always valid after rune conversion.
		for _, r := range ch {
			if r == '\uFFFD' {
				t.Errorf("chunk %d contains replacement character (broken UTF-8)", i)
				break
			}
		}
	}
}

func TestChunkTextOverlap(t *testing.T) {
	t.Parallel()
	// Verify that chunks overlap — content from end of chunk[0] must appear in chunk[1].
	text := strings.Repeat("abcdefghij ", 200) // ~11 chars each, total ~2200
	chunks := chunkText(text)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks for %d runes, got %d", len([]rune(text)), len(chunks))
	}
	// Take a small fragment from near the end of chunk[0] and verify it exists in chunk[1].
	fragment := chunks[0][len(chunks[0])-50:]
	if !strings.Contains(chunks[1], fragment) {
		t.Errorf("expected overlap: fragment from end of chunk[0] not found in chunk[1]\nfragment: %q\nchunk[1] start: %q", fragment, chunks[1][:50])
	}
}

func TestSplitByParagraphs(t *testing.T) {
	t.Parallel()
	text := "func main() {\n    fmt.Println(\"hello\")\n}\n\nfunc helper() {\n    return 42\n}\n\nfunc another() {\n    // short\n}"
	blocks := splitByParagraphs(text, 10, 2000)
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks, got %d", len(blocks))
	}
}

func TestSplitByParagraphsMergeSmall(t *testing.T) {
	t.Parallel()
	text := "a\n\nb\n\nc\n\nd"
	blocks := splitByParagraphs(text, 10, 2000)
	// All blocks are tiny (1 char), should be merged.
	if len(blocks) != 1 {
		t.Fatalf("expected 1 merged block, got %d", len(blocks))
	}
}

func TestSplitGoBlocks(t *testing.T) {
	t.Parallel()
	code := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n\nfunc helper() int {\n\treturn 42\n}\n\ntype Config struct {\n\tName string\n}\n"
	blocks := splitGoBlocks(code)
	// Expect: 1 (package+import) + 2 (funcs) + 1 (type) = 4
	if len(blocks) < 3 {
		t.Fatalf("expected at least 3 blocks, got %d", len(blocks))
	}
	// First block should contain package declaration.
	if !strings.Contains(blocks[0], "package main") {
		t.Errorf("first block should contain package declaration")
	}
	// Last block should contain type.
	if !strings.Contains(blocks[len(blocks)-1], "type Config") {
		t.Errorf("last block should contain type declaration")
	}
}

func TestSplitCSharpBlocks(t *testing.T) {
	t.Parallel()
	code := "using System;\nusing System.Threading.Tasks;\nusing Microsoft.AspNetCore.Mvc;\nusing Microsoft.Extensions.Logging;\n\nnamespace MyApp.Controllers\n{\n    /// <summary>\n    /// Controller for managing items in the system.\n    /// Provides CRUD operations for item resources.\n    /// </summary>\n    public class ItemController : ControllerBase\n    {\n        private readonly ILogger _logger;\n\n        [HttpGet]\n        public async Task<IActionResult> Get()\n        {\n            return Ok();\n        }\n\n        public void Delete(int id)\n        {\n            // delete the item\n        }\n    }\n}\n"
	blocks := splitCSharpBlocks(code)
	if len(blocks) < 2 {
		t.Fatalf("expected at least 2 blocks, got %d", len(blocks))
	}
}

func TestSplitPythonBlocks(t *testing.T) {
	t.Parallel()
	code := "import os\n\ndef main():\n    print('hello')\n\nclass Config:\n    def __init__(self):\n        self.name = ''\n\ndef helper():\n    return 42\n"
	blocks := splitPythonBlocks(code)
	// Expect: 1 (import) + 1 (main) + 1 (class) + 1 (helper) = 4
	if len(blocks) < 3 {
		t.Fatalf("expected at least 3 blocks, got %d", len(blocks))
	}
	// First block should contain import.
	if !strings.Contains(blocks[0], "import os") {
		t.Errorf("first block should contain import")
	}
}

func TestSplitAnsibleTasks(t *testing.T) {
	t.Parallel()
	content := "---\n- hosts: all\n  tasks:\n    - name: Install packages\n      ansible.builtin.apt:\n        name: nginx\n    - name: Start service\n      ansible.builtin.systemd:\n        name: nginx\n        state: started\n"
	if !isAnsibleTasks(content) {
		t.Fatal("expected isAnsibleTasks to return true")
	}
	blocks := splitAnsibleTasks(content, "roles/nginx/tasks/main.yml")
	if len(blocks) < 2 {
		t.Fatalf("expected at least 2 blocks, got %d", len(blocks))
	}
	// First block should contain file header.
	if !strings.Contains(blocks[0], "# File:") {
		t.Errorf("first block should contain file header")
	}
}

func TestIsAnsibleTasksFalse(t *testing.T) {
	t.Parallel()
	// Regular YAML config should not be detected as Ansible.
	content := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\n"
	if isAnsibleTasks(content) {
		t.Fatal("expected isAnsibleTasks to return false for k8s manifest")
	}
}

func TestDescribeWorkloadReplicas(t *testing.T) {
	t.Parallel()
	for spec, want := range map[string]string{
		"spec: {}":                ", 1 replica.",
		"spec:\n  replicas:":      ", 1 replica.",
		"spec:\n  replicas: null": ", 1 replica.",
		"spec:\n  replicas: 0":    ", 0 replicas.",
		"spec:\n  replicas: 3":    ", 3 replicas.",
	} {
		for _, kind := range []string{"Deployment", "StatefulSet"} {
			got := describeK8sDoc("apiVersion: apps/v1\nkind: " + kind + "\nmetadata:\n  name: api\n" + spec + "\n")
			if !strings.Contains(got, want) {
				t.Errorf("%s with %q: %q, want %q", kind, spec, got, want)
			}
		}
	}
}

func TestPreprocessYAMLDeployment(t *testing.T) {
	t.Parallel()
	content := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: catalog
  namespace: 12e34
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: catalog
          image: registry.example.org/demo/catalog:1.0
          ports:
            - containerPort: 8000
            - containerPort: 8001
          resources:
            requests:
              cpu: 100m
              memory: 128Mi
            limits:
              cpu: "1"
              memory: 512Mi
        - name: sidecar
          image: busybox:latest
      volumes:
        - name: config-vol
          configMap:
            name: catalog-config
        - name: data
          persistentVolumeClaim:
            claimName: catalog-data
`
	result := preprocessYAML("apps/catalog/deployment.yaml", content)

	// Must contain the description before the separator.
	if !strings.Contains(result, "---\n") {
		t.Fatal("expected separator between description and original YAML")
	}

	desc := result[:strings.Index(result, "\n---\n")]

	if !strings.Contains(desc, `Deployment "catalog"`) {
		t.Error("expected Deployment name in description")
	}
	if !strings.Contains(desc, `namespace "12e34"`) {
		t.Error("expected namespace in description")
	}
	if !strings.Contains(desc, "1 replica") {
		t.Error("expected replica count in description")
	}
	if !strings.Contains(desc, `Container "catalog"`) {
		t.Error("expected container name in description")
	}
	if !strings.Contains(desc, "registry.example.org/demo/catalog:1.0") {
		t.Error("expected image in description")
	}
	if !strings.Contains(desc, "8000") {
		t.Error("expected port 8000 in description")
	}
	if !strings.Contains(desc, `Container "sidecar"`) {
		t.Error("expected sidecar container in description")
	}
	if !strings.Contains(desc, "Resources:") {
		t.Error("expected resources in description")
	}
	if !strings.Contains(desc, "cpu=100m") {
		t.Error("expected cpu request in description")
	}
	if !strings.Contains(desc, "Volumes:") {
		t.Error("expected volumes in description")
	}
	if !strings.Contains(desc, "(ConfigMap: catalog-config)") {
		t.Error("expected ConfigMap volume in description")
	}
	if !strings.Contains(desc, "(PVC: catalog-data)") {
		t.Error("expected PVC volume in description")
	}

	// Original YAML must still be present.
	if !strings.Contains(result, "apiVersion: apps/v1") {
		t.Error("expected original YAML to be preserved")
	}
}

func TestPreprocessYAMLHelmRelease(t *testing.T) {
	t.Parallel()
	content := `apiVersion: helm.toolkit.fluxcd.io/v2beta1
kind: HelmRelease
metadata:
  name: ingress-nginx
  namespace: ingress-nginx
spec:
  chart:
    spec:
      chart: ingress-nginx
      version: 4.8.3
      sourceRef:
        kind: HelmRepository
        name: ingress-nginx-repo
  values:
    controller:
      replicaCount: 2
      service:
        type: LoadBalancer
`
	result := preprocessYAML("apps/ingress/helmrelease.yaml", content)
	desc := result[:strings.Index(result, "\n---\n")]

	if !strings.Contains(desc, `HelmRelease "ingress-nginx"`) {
		t.Error("expected HelmRelease name")
	}
	if !strings.Contains(desc, `namespace "ingress-nginx"`) {
		t.Error("expected namespace")
	}
	if !strings.Contains(desc, "ingress-nginx version 4.8.3") {
		t.Error("expected chart name and version")
	}
	if !strings.Contains(desc, "ingress-nginx-repo") {
		t.Error("expected source ref name")
	}
	if !strings.Contains(desc, "Values:") {
		t.Error("expected values section")
	}
	if !strings.Contains(desc, "replicaCount=2") {
		t.Error("expected flattened values")
	}
}

func TestPreprocessYAMLService(t *testing.T) {
	t.Parallel()
	content := `apiVersion: v1
kind: Service
metadata:
  name: catalog
  namespace: workshop
spec:
  type: ClusterIP
  ports:
    - port: 8000
      targetPort: 8000
      protocol: TCP
    - port: 8001
      targetPort: 8001
      protocol: TCP
  selector:
    app.kubernetes.io/name: catalog
`
	result := preprocessYAML("apps/catalog/service.yaml", content)
	desc := result[:strings.Index(result, "\n---\n")]

	if !strings.Contains(desc, `Service "catalog" (ClusterIP)`) {
		t.Error("expected Service with type")
	}
	if !strings.Contains(desc, "8000/TCP -> 8000") {
		t.Error("expected port mapping")
	}
	if !strings.Contains(desc, "Selector:") {
		t.Error("expected selector")
	}
	if !strings.Contains(desc, "app.kubernetes.io/name=catalog") {
		t.Error("expected selector value")
	}
}

func TestPreprocessYAMLNonK8s(t *testing.T) {
	t.Parallel()
	content := `database:
  host: localhost
  port: 5432
  name: mydb
`
	result := preprocessYAML("config/database.yaml", content)
	// Non-K8s YAML should be returned unchanged.
	if result != content {
		t.Errorf("expected non-K8s YAML to be unchanged, got:\n%s", result)
	}
}

func TestPreprocessYAMLMultiDoc(t *testing.T) {
	t.Parallel()
	content := `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default
data:
  KEY1: value1
  KEY2: value2
---
apiVersion: v1
kind: Service
metadata:
  name: app-svc
  namespace: default
spec:
  ports:
    - port: 80
      targetPort: 8080
`
	result := preprocessYAML("apps/multi.yaml", content)

	// Should contain descriptions for both documents.
	if !strings.Contains(result, `ConfigMap "app-config"`) {
		t.Error("expected ConfigMap description")
	}
	if !strings.Contains(result, `Service "app-svc"`) {
		t.Error("expected Service description")
	}
	if !strings.Contains(result, "KEY1") {
		t.Error("expected ConfigMap keys")
	}
	// Original YAML must be preserved.
	if !strings.Contains(result, "kind: ConfigMap") {
		t.Error("expected original ConfigMap YAML")
	}
	if !strings.Contains(result, "kind: Service") {
		t.Error("expected original Service YAML")
	}
}

func TestParseFileGoAddsHeader(t *testing.T) {
	t.Parallel()
	code := "package main\n\nfunc main() {\n}\n"
	chunks := parseFile("cmd/main.go", code, false)
	if len(chunks) == 0 {
		t.Fatal("expected at least 1 chunk")
	}
	if !strings.Contains(chunks[0].text, "# File: cmd/main.go") {
		t.Errorf("first chunk should contain file path header, got: %s", chunks[0].text[:min(100, len(chunks[0].text))])
	}
}
