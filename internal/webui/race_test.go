//go:build race

package webui

// The race detector makes a sync.Pool drop some of what it is given, so that
// the regular expressions of indexing allocate their state again and again.
// Allocations measured under it are several times those of the server.
const raceDetector = true
