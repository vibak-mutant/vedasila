// Command go_notices emits license documents and source attributions for a release binary.
package main

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

var licenseName = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|patents|copyright)($|[.\-_])`)
var comments = regexp.MustCompile(`(?m)^[ \t]*(?://[^\n]*(?:\n[ \t]*//[^\n]*)*|/\*[\s\S]*?\*/)`)
var attribution = regexp.MustCompile(`(?i)copyright|spdx-license-identifier|permission (is|to)|copied from|redistribut`)

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
func read(path string) []byte { data, err := os.ReadFile(path); check(err); return data }

type pkg struct {
	Dir      string
	Standard bool
	Module   struct {
		Main               bool
		Path, Version, Dir string
	}
	GoFiles, SFiles, HFiles, CFiles, CXXFiles []string
}
type catalog struct {
	modules, documents map[string]string
	excerpts           map[string]map[string]bool
	seen               map[string]bool
}

func (c catalog) collect(p pkg) {
	if p.Module.Main {
		return
	}
	root, prefix := p.Module.Dir, p.Module.Path+"@"+p.Module.Version
	if p.Standard {
		root, prefix = runtime.GOROOT(), "Go "+runtime.Version()
	}
	origin := func(path string) string {
		rel, err := filepath.Rel(root, path)
		check(err)
		if !filepath.IsLocal(rel) {
			log.Fatal("unexpected source path ", path)
		}
		return prefix + "/" + filepath.ToSlash(rel)
	}
	record := func(path string, d fs.DirEntry) {
		if !d.IsDir() && licenseName.MatchString(d.Name()) {
			c.documents[origin(path)] = string(read(path))
		}
	}
	if p.Standard {
		for dir := p.Dir; !c.seen[dir]; dir = filepath.Dir(dir) {
			c.seen[dir] = true
			entries, err := os.ReadDir(dir)
			check(err)
			for _, d := range entries {
				record(filepath.Join(dir, d.Name()), d)
			}
			if dir == root {
				break
			}
		}
	} else if _, ok := c.modules[p.Module.Path]; !ok {
		c.modules[p.Module.Path] = p.Module.Version
		before := len(c.documents)
		check(filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			record(path, d)
			return nil
		}))
		if len(c.documents) == before {
			log.Fatal("no license documents for ", prefix)
		}
	}
	for _, name := range slices.Concat(p.GoFiles, p.SFiles, p.HFiles, p.CFiles, p.CXXFiles) {
		path := filepath.Join(p.Dir, name)
		for _, block := range comments.FindAll(read(path), -1) {
			if !attribution.Match(block) {
				continue
			}
			key := string(block)
			if c.excerpts[key] == nil {
				c.excerpts[key] = map[string]bool{}
			}
			c.excerpts[key][origin(path)] = true
		}
	}
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go_notices BINARY")
	}
	path := os.Args[1]
	info, err := buildinfo.ReadFile(path)
	check(err)
	settings := map[string]string{}
	cmd := exec.Command("go", "list", "-deps", "-json", "-mod=readonly", "-buildvcs=false", info.Path)
	cmd.Env = os.Environ()
	cmd.Stderr = os.Stderr
	for _, s := range info.Settings {
		if s.Key == "-tags" {
			log.Fatal("review custom build tags")
		}
		settings[s.Key] = s.Value
		if strings.HasPrefix(s.Key, "GO") || s.Key == "CGO_ENABLED" {
			cmd.Env = append(cmd.Env, s.Key+"="+s.Value)
		}
	}
	if settings["CGO_ENABLED"] != "0" || info.GoVersion != runtime.Version() {
		log.Fatal("requires CGO disabled and original Go toolchain")
	}
	deps := map[string]string{}
	for _, d := range info.Deps {
		if d.Replace != nil {
			log.Fatal("review replaced modules")
		}
		deps[d.Path] = d.Version
	}
	data, err := cmd.Output()
	check(err)
	dec := json.NewDecoder(bytes.NewReader(data))
	c := catalog{map[string]string{}, map[string]string{}, map[string]map[string]bool{}, map[string]bool{}}
	for dec.More() {
		var p pkg
		check(dec.Decode(&p))
		c.collect(p)
	}
	if !maps.Equal(c.modules, deps) {
		log.Fatal("package graph differs from binary")
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Third-party notices\nGo toolchain: %s\nTarget: %s/%s\nBinary SHA-256: %x\n\nLinked external modules\n", info.GoVersion, settings["GOOS"], settings["GOARCH"], sha256.Sum256(read(path)))
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		fmt.Fprintln(&out, name, deps[name])
	}
	for _, name := range slices.Sorted(maps.Keys(c.documents)) {
		fmt.Fprintf(&out, "\n=== %s ===\n%s\n", name, c.documents[name])
	}
	for _, body := range slices.Sorted(maps.Keys(c.excerpts)) {
		fmt.Fprintf(&out, "\n=== Source attribution ===\n%s\n%s\n", strings.Join(slices.Sorted(maps.Keys(c.excerpts[body])), "\n"), body)
	}
	_, err = out.WriteTo(os.Stdout)
	check(err)
}
