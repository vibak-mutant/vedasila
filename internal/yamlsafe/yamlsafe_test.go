package yamlsafe

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

func utf16Bytes(s string, little bool) []byte {
	out := []byte{0xfe, 0xff}
	if little {
		out = []byte{0xff, 0xfe}
	}
	for _, u := range utf16.Encode([]rune(s)) {
		if little {
			out = append(out, byte(u), byte(u>>8))
		} else {
			out = append(out, byte(u>>8), byte(u))
		}
	}
	return out
}

func TestParseRefusesDirectivesInEveryForm(t *testing.T) {
	const tag, version = "%TAG !a! tag:example.org,2000:\n---\n- !a!b c\n", "%YAML 1.1\n---\na: 1\n"
	cases := map[string][]byte{
		"UTF-16LE":          utf16Bytes(tag, true),
		"UTF-16BE":          utf16Bytes(tag, false),
		"after a comment":   []byte("# c\n\n" + tag),
		"after a document":  []byte("a: 1\n...\n" + tag),
		"after byte orders": []byte("\ufeff\ufeff" + tag),
		"after a BOM line":  []byte("# c\n\ufeff" + tag),
	}
	for name, lineBreak := range map[string]string{"LF": "\n", "CR": "\r", "CRLF": "\r\n", "NEL": "\u0085", "LS": "\u2028", "PS": "\u2029"} {
		for directive, text := range map[string]string{"TAG": tag, "YAML": version} {
			cases[directive+" with "+name] = []byte(strings.ReplaceAll("# c\n"+text, "\n", lineBreak))
		}
	}
	for name, content := range cases {
		if _, err := Parse(content); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseReadsOtherContent(t *testing.T) {
	for name, content := range map[string]string{
		"percent in a value":  "a: 100%\nb: \"%TAG\"\n",
		"indented block":      "a: |\n  %TAG !a! t\n",
		"comment":             "# %TAG !a! t\na: 1\n",
		"byte order mark":     "\ufeffa: 1\n",
		"letters of any kind": "a: п\u2028b: 2\n",
		"empty":               "",
	} {
		if _, err := Parse([]byte(content)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Parse([]byte("a: [\n")); err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("malformed: %v", err)
	}
}
