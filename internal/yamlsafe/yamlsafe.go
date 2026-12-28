// Package yamlsafe parses YAML which whoever can write to a repository controls.
package yamlsafe

import (
	"errors"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// refusal says why content is not parsed at all. It never quotes the content.
type refusal string

func (r refusal) Error() string { return string(r) }

// Is makes every refusal match ErrRefused.
func (r refusal) Is(target error) bool { return target == ErrRefused }

var (
	// ErrRefused matches the content which is not given to the parser.
	ErrRefused = errors.New("YAML is not read")

	errEncoding  error = refusal("not UTF-8")
	errDirective error = refusal("YAML directives are not read")
	errPanic           = errors.New("YAML parser panicked")
)

// Parse reads the first document of content into nodes. Nodes run no tag and
// expand no alias. They take up to some two hundred times the size of the
// content, so the caller bounds that size.
//
// Content with a directive is refused before it is parsed: the library copies
// the prefix of a %TAG directive into every node which uses its handle, so that
// a small file takes gigabytes. Only UTF-8 is parsed: the library also reads
// UTF-16 with a byte order mark, in which a directive would not be seen here.
func Parse(content []byte) (document yaml.Node, err error) {
	if !utf8.Valid(content) {
		return yaml.Node{}, errEncoding
	}
	if hasDirective(content) {
		return yaml.Node{}, errDirective
	}
	// The library panics on some malformed input.
	defer func() {
		if recover() != nil {
			document, err = yaml.Node{}, errPanic
		}
	}()
	if err := yaml.Unmarshal(content, &document); err != nil {
		return yaml.Node{}, err
	}
	return document, nil
}

// hasDirective reports a line which starts with "%", as a directive does, with
// any line break of the library. Such a line can also continue a quoted scalar;
// that is refused too.
func hasDirective(content []byte) bool {
	start := true
	for _, r := range string(content) {
		switch r {
		case '\n', '\r', '\u0085', '\u2028', '\u2029':
			start = true
		case '\ufeff': // the library skips it at the start of a line
		case '%':
			if start {
				return true
			}
		default:
			start = false
		}
	}
	return false
}
