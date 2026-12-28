// Package catalog holds the workspaces and their sources: those of the
// configuration together with those added in the web interface.
package catalog

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

const (
	// DefaultID is the workspace which holds every source of an installation
	// without a configured list of workspaces.
	DefaultID = "default"
	// DefaultName is its name until somebody gives it one.
	DefaultName = "Default"

	// MaxName bounds the name of a workspace in characters.
	MaxName = 100
	// maxSlug bounds the generated part of an ID and leaves room for a number.
	maxSlug = 40
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidID reports whether a string can be the ID of a workspace.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidName reports whether a string can be the name of a workspace.
func ValidName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && utf8.ValidString(name) &&
		utf8.RuneCountInString(name) <= MaxName &&
		!strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

// Overlap reports whether two sources can reach the same files of one
// repository. Sources of different workspaces must not.
func Overlap(a, b indexer.RepoConfig) bool {
	return a.SameGit(b) && (sourcetree.Within(a.ClientRoot, b.ClientRoot) || sourcetree.Within(b.ClientRoot, a.ClientRoot))
}

// cyrillic spells the letters of Russian, Ukrainian, Belarusian and Kazakh in
// ASCII, so that an ID stays readable.
var cyrillic = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e", 'ж': "zh", 'з': "z", 'и': "i",
	'й': "y", 'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t",
	'у': "u", 'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "",
	'э': "e", 'ю': "yu", 'я': "ya",
	'є': "ye", 'і': "i", 'ї': "yi", 'ґ': "g", 'ў': "u",
	'ә': "a", 'ғ': "g", 'қ': "q", 'ң': "ng", 'ө': "o", 'ұ': "u", 'ү': "u", 'һ': "h",
}

// slug makes the readable part of an ID from a name.
func slug(name string) string {
	var out strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		text, known := cyrillic[r]
		switch {
		case known:
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			text = string(r)
		default:
			dash = out.Len() > 0
			continue
		}
		if text == "" {
			continue
		}
		if dash {
			out.WriteByte('-')
			dash = false
		}
		out.WriteString(text)
		if out.Len() >= maxSlug {
			break
		}
	}
	id := out.String()
	if len(id) > maxSlug {
		id = id[:maxSlug]
	}
	if id = strings.Trim(id, "-"); id == "" {
		return "workspace"
	}
	return id
}

// numbered gives the candidates for a free identifier: base, base-2, base-3.
func numbered(base string, n int) string {
	if n < 2 {
		return base
	}
	return base + "-" + strconv.Itoa(n)
}
