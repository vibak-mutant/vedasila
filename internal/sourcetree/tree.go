// Package sourcetree defines file identities and path policy shared by
// providers, indexing, and retrieval.
package sourcetree

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// Entry describes one item in a complete listing. ID identifies the contents.
type Entry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // "blob" or "tree"
	Mode string `json:"mode"`
}

// MaxFileSize limits a single file read. A partial preview cannot be indexed.
const MaxFileSize = 2 << 20

var ErrFileTooLarge = errors.New("file exceeds size limit")

// NormalizeExclusions converts directory suffixes to repository-relative
// prefixes. Reject unsupported patterns rather than accidentally publishing
// files the operator intended to hide. Never mutate shared configuration.
func NormalizeExclusions(dirs []string) ([]string, error) {
	if dirs == nil {
		return nil, nil
	}
	out := make([]string, len(dirs))
	for i, dir := range dirs {
		for _, suffix := range []string{"/", "/*", "/**"} {
			if prefix, ok := strings.CutSuffix(dir, suffix); ok {
				dir = prefix
				break
			}
		}
		if !fs.ValidPath(dir) || dir == "." || dir != strings.TrimSpace(dir) || strings.ContainsAny(dir, "\\\x00*?[]{}") {
			return nil, fmt.Errorf("exclude[%d] must be a repository-relative path without wildcards", i)
		}
		out[i] = dir
	}
	return out, nil
}

// IsExcluded checks a repository-relative path against normalized prefixes.
func IsExcluded(path string, excludeDirs []string) bool {
	for _, dir := range excludeDirs {
		if strings.HasPrefix(path, dir+"/") || path == dir {
			return true
		}
	}
	return false
}
