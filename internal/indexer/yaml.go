package indexer

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/vibak-mutant/vedasila/internal/yamlsafe"
)

// The generated description of a YAML document only adds to the document, which
// is indexed as it is. These bounds keep a hostile one from taking memory out of
// proportion to its size; past one of them there is no description.
const (
	// maxDescribedYAML is the largest document which is parsed: its nodes take
	// up to some two hundred times its size.
	maxDescribedYAML = 256 << 10
	// Aliases repeat what their anchor holds, one level after another without
	// bound, and an anchor can hold itself. What a document stands for, counted
	// as one for each value and one for each byte of its keys and scalars, is at
	// most this many times its size, and no deeper than maxYAMLDepth.
	yamlExpansion = 4
	yamlAllowance = 1 << 10
	maxYAMLDepth  = 256
)

var errYAMLTooLarge = errors.New("YAML document is too large to describe")

// unmarshalYAMLStringy unmarshals YAML into map[string]interface{} with all
// scalar values preserved as strings. This avoids YAML 1.1 quirks where
// values like "12e34" are interpreted as floats (scientific notation).
func unmarshalYAMLStringy(data []byte) (map[string]interface{}, error) {
	if len(data) > maxDescribedYAML {
		return nil, errYAMLTooLarge
	}
	node, err := yamlsafe.Parse(data)
	if err != nil {
		return nil, err
	}
	if node.Kind != yaml.DocumentNode || len(node.Content) == 0 {
		return nil, fmt.Errorf("not a YAML document")
	}
	e := expansion{left: yamlExpansion*len(data) + yamlAllowance}
	result := e.mapping(node.Content[0], 0)
	if e.exceeded {
		return nil, errYAMLTooLarge
	}
	if result == nil {
		return nil, fmt.Errorf("not a YAML mapping")
	}
	return result, nil
}

// expansion turns nodes into values while it follows aliases within the bounds.
type expansion struct {
	left     int
	exceeded bool
}

// take counts one value and size bytes of it.
func (e *expansion) take(size, depth int) bool {
	e.left -= 1 + size
	e.exceeded = e.exceeded || e.left < 0 || depth > maxYAMLDepth
	return !e.exceeded
}

// mapping converts a yaml.Node mapping into map[string]interface{}.
func (e *expansion) mapping(n *yaml.Node, depth int) map[string]interface{} {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	m := make(map[string]interface{}, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content) && !e.exceeded; i += 2 {
		key := n.Content[i].Value
		if !e.take(len(key), depth) {
			break
		}
		m[key] = e.value(n.Content[i+1], depth+1)
	}
	return m
}

// value converts a yaml.Node to a Go value, keeping scalars as strings.
func (e *expansion) value(n *yaml.Node, depth int) interface{} {
	if !e.take(len(n.Value), depth) {
		return nil
	}
	switch n.Kind {
	case yaml.MappingNode:
		return e.mapping(n, depth)
	case yaml.SequenceNode:
		s := make([]interface{}, 0, len(n.Content))
		for _, child := range n.Content {
			if e.exceeded {
				break
			}
			s = append(s, e.value(child, depth+1))
		}
		return s
	case yaml.AliasNode:
		if n.Alias != nil {
			return e.value(n.Alias, depth+1)
		}
		return n.Value
	default:
		return n.Value
	}
}
