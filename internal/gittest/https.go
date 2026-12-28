// Package gittest serves a disposable repository over smart HTTPS for tests.
package gittest

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Server is a repository with one commit on main, which holds docs/guide.md.
type Server struct {
	// URL is the address of the repository, CA the file of the certificate which
	// signs that of the server.
	URL, CA string
	// RefuseContent keeps listing references and refuses every fetch.
	RefuseContent atomic.Bool

	mu            sync.Mutex
	password      string
	requests      int
	authorization map[string]bool
	certificates  map[string]bool
	headers       map[string]bool
}

// New starts a server. With a password it serves only the user "reader" who
// gives it.
func New(t *testing.T, password string) *Server {
	t.Helper()
	dir := t.TempDir()
	bare, work := filepath.Join(dir, "handbook.git"), filepath.Join(dir, "work")
	isolated := []string{"HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	git := func(in string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir, cmd.Env = in, append([]string{"PATH=" + os.Getenv("PATH")}, isolated...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(dir, "init", "--quiet", "--bare", "-b", "main", bare)
	git(dir, "init", "--quiet", "-b", "main", work)
	if err := os.MkdirAll(filepath.Join(work, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "docs", "guide.md"), []byte("# Guide\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "-A")
	git(work, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Add example")
	git(work, "push", "--quiet", bare, "HEAD:refs/heads/main")

	backend := &cgi.Handler{Path: filepath.Join(git(dir, "--exec-path"), "git-http-backend"),
		Env: append([]string{"GIT_PROJECT_ROOT=" + dir, "GIT_HTTP_EXPORT_ALL=1"}, isolated...)}
	s := &Server{CA: filepath.Join(dir, "ca.pem"), password: password, authorization: map[string]bool{},
		certificates: map[string]bool{}, headers: map[string]bool{}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests++
		s.authorization[r.Header.Get("Authorization")] = true
		s.headers[r.Header.Get("X-Token")] = true
		for _, c := range r.TLS.PeerCertificates {
			s.certificates[c.Subject.CommonName] = true
		}
		s.mu.Unlock()
		if user, got, _ := r.BasicAuth(); s.password != "" && (user != "reader" || got != s.password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if s.RefuseContent.Load() && fetches(t, r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	// A client certificate is asked for and recorded, never required.
	server.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)
	s.URL = server.URL + "/handbook.git"
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(s.CA, certificate, 0600); err != nil {
		t.Fatal(err)
	}
	return s
}

// fetches reports a request for objects and leaves its body readable.
func fetches(t *testing.T, r *http.Request) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return false
		}
		if body, err = io.ReadAll(z); err != nil {
			t.Error(err)
		}
	}
	return bytes.Contains(body, []byte("command=fetch"))
}

// ClientCertificate reports whether a request came with a client certificate of
// this common name.
func (s *Server) ClientCertificate(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.certificates[name]
}

// Token reports whether a request brought this value of the header X-Token.
func (s *Server) Token(value string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headers[value]
}

// ClientKeyPair writes a self-signed client certificate and its key.
func ClientKeyPair(t *testing.T, name string) (certificate, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	public, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certificate, key = filepath.Join(dir, name+".pem"), filepath.Join(dir, name+".key")
	for path, block := range map[string]*pem.Block{certificate: {Type: "CERTIFICATE", Bytes: public}, key: {Type: "PRIVATE KEY", Bytes: secret}} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return certificate, key
}

// Requests counts the requests which passed the TLS handshake.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Received reports whether a request brought the password of the user "reader".
func (s *Server) Received(password string) bool {
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth("reader", password)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authorization[r.Header.Get("Authorization")]
}
