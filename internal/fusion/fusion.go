// Package fusion merges several independently ranked candidate lists into a
// single ordering using Reciprocal Rank Fusion (Cormack et al., 2009).
//
// Every source votes for a key with 1/(k + rank), where rank is 1-based, and
// the votes are summed. This is the same math already used for the hybrid
// heading search in internal/store (k = 60), kept identical on purpose so the
// two fusion paths stay comparable.
//
// The package is pure: no I/O, no logging, no dependencies outside the
// standard library.
package fusion

import "sort"

// DefaultK is the canonical RRF smoothing constant from Cormack et al. 2009.
const DefaultK = 60.0

// Scored is one fused candidate: the key and its accumulated RRF score.
type Scored struct {
	Key   string
	Score float64
}

// RRF merges ranked lists of keys via Reciprocal Rank Fusion.
//
// Each list contributes weights[i] * 1/(k + rank) to every key it contains,
// where rank is the 1-based position of the key in that list. Results are
// returned in descending score order.
//
// Edge-case behaviour (all deliberate, all covered by tests):
//
//   - Determinism: ties are broken lexicographically by key, so the output is
//     fully determined by the input despite the internal map.
//   - Empty lists among the inputs are allowed and simply contribute nothing.
//     This is the degradation path used when one of the search signals is
//     unavailable. A nil or empty lists argument yields an empty (non-nil)
//     result rather than a panic.
//   - weights == nil means every source has weight 1.0. If weights is given but
//     its length differs from len(lists), the mismatch is tolerated instead of
//     being an error: surplus weights are ignored and missing ones default to
//     1.0. Callers assembling a variable number of signals therefore cannot
//     break fusion by forgetting to resize the weight slice.
//   - Duplicate keys within one list count only once, at their first (best)
//     position. Later occurrences are ignored.
//   - k <= 0 is invalid (it would make the reciprocal blow up or go negative)
//     and is silently coerced to DefaultK.
func RRF(lists [][]string, k float64, weights []float64) []Scored {
	if k <= 0 {
		k = DefaultK
	}

	scores := make(map[string]float64)
	// order preserves first-appearance order of keys so that the pre-sort
	// state does not depend on Go's randomized map iteration.
	order := make([]string, 0)

	for i, list := range lists {
		weight := 1.0
		if i < len(weights) {
			weight = weights[i]
		}

		seen := make(map[string]struct{}, len(list))
		rank := 0
		for _, key := range list {
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			rank++

			if _, known := scores[key]; !known {
				order = append(order, key)
			}
			scores[key] += weight / (k + float64(rank))
		}
	}

	out := make([]Scored, 0, len(order))
	for _, key := range order {
		out = append(out, Scored{Key: key, Score: scores[key]})
	}

	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Score != out[b].Score {
			return out[a].Score > out[b].Score
		}
		return out[a].Key < out[b].Key
	})

	return out
}

// DedupeByFirst returns the keys in their original order, keeping only the
// first occurrence of each. It is used to collapse a ranked list of chunk keys
// into the list of distinct documents they belong to. A nil or empty input
// yields an empty (non-nil) slice.
func DedupeByFirst(keys []string) []string {
	out := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}
