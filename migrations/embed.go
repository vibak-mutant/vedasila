// Package migrations embeds the schema used by VedaSila at startup.
package migrations

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

//go:embed 000001_initial.up.sql
var initialUp string

//go:embed 000001_initial.down.sql
var InitialDown string

// PersonalKeysUp creates the table of the personal access keys, and
// PersonalKeysDown removes it.
var (
	//go:embed personal_keys.up.sql
	PersonalKeysUp string
	//go:embed personal_keys.down.sql
	PersonalKeysDown string
)

// SourceBindingsUp creates the table which records whose data the index of a
// source holds, and SourceBindingsDown removes it.
var (
	//go:embed source_bindings.up.sql
	SourceBindingsUp string
	//go:embed source_bindings.down.sql
	SourceBindingsDown string
)

// CatalogUp creates the catalog of workspaces and sources, and CatalogDown
// removes it.
var (
	//go:embed catalog.up.sql
	CatalogUp string
	//go:embed catalog.down.sql
	CatalogDown string
)

// InitialUp renders only the numeric dimension. PostgreSQL cannot bind a
// parameter for the type modifier in vector(N).
func InitialUp(dim int) (string, error) {
	if dim <= 0 || dim > 65535 {
		return "", fmt.Errorf("invalid embedding dimension: %d (must be 1..65535)", dim)
	}
	return strings.ReplaceAll(initialUp, "{{dimension}}", strconv.Itoa(dim)), nil
}
