//go:build !unix

package indexer

import "context"

// The clone directory belongs to a single process on these platforms.
func lockCloneFile(context.Context, string) (func(), error) { return func() {}, nil }
