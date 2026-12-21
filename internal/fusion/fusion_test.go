package fusion

import (
	"math"
	"reflect"
	"testing"
)

// keysOf projects the fused result down to the ordering under test.
func keysOf(scored []Scored) []string {
	out := make([]string, 0, len(scored))
	for _, s := range scored {
		out = append(out, s.Key)
	}
	return out
}

func TestRRF(t *testing.T) {
	tests := []struct {
		name    string
		lists   [][]string
		k       float64
		weights []float64
		want    []string
	}{
		{
			name:  "single list keeps its order",
			lists: [][]string{{"a", "b", "c", "d"}},
			k:     60,
			want:  []string{"a", "b", "c", "d"},
		},
		{
			name: "top of every list wins",
			lists: [][]string{
				{"win", "a", "b"},
				{"win", "c", "d"},
				{"win", "e", "f"},
			},
			k:    60,
			want: []string{"win", "a", "c", "e", "b", "d", "f"},
			// win: 3 * 1/61 = 0.049180
			// a/c/e: 1/62 = 0.016129 each, tie broken by key
			// b/d/f: 1/63 = 0.015873 each, tie broken by key
		},
		{
			name: "three thirds beat one first",
			lists: [][]string{
				{"solo", "x1", "spread"},
				{"y1", "y2", "spread"},
				{"z1", "z2", "spread"},
			},
			k: 60,
			// spread: 3 * 1/63       = 3 * 0.0158730 = 0.0476190
			// solo:       1/61       =                 0.0163934
			// y1, z1:     1/61 each  =                 0.0163934 (tie with solo)
			// x1, y2, z2: 1/62 each  =                 0.0161290
			// So "spread" wins outright, then the three rank-1 keys tie and are
			// ordered lexicographically: solo, y1, z1; then the rank-2 tie:
			// x1, y2, z2.
			want: []string{"spread", "solo", "y1", "z1", "x1", "y2", "z2"},
		},
		{
			name:  "empty lists among non-empty ones contribute nothing",
			lists: [][]string{{}, {"a", "b"}, nil, {"b", "a"}, {}},
			k:     60,
			// a: 1/61 + 1/62 = b: 1/62 + 1/61 -> exact tie, lexicographic order
			want: []string{"a", "b"},
		},
		{
			name:  "all lists empty",
			lists: [][]string{{}, nil, {}},
			k:     60,
			want:  []string{},
		},
		{
			name:  "no lists at all",
			lists: nil,
			k:     60,
			want:  []string{},
		},
		{
			name: "weights change the outcome",
			lists: [][]string{
				{"cheap", "other"},
				{"pricey", "other"},
			},
			k:       60,
			weights: []float64{1.0, 5.0},
			// cheap:  1 * 1/61 = 0.016393
			// pricey: 5 * 1/61 = 0.081967
			// other:  1 * 1/62 + 5 * 1/62 = 6/62 = 0.096774
			want: []string{"other", "pricey", "cheap"},
		},
		{
			name: "zero weight silences a source",
			lists: [][]string{
				{"muted", "shared"},
				{"loud", "shared"},
			},
			k:       60,
			weights: []float64{0.0, 1.0},
			// muted: 0; loud: 1/61 = 0.016393; shared: 1/62 = 0.016129
			want: []string{"loud", "shared", "muted"},
		},
		{
			name:    "surplus weights are ignored",
			lists:   [][]string{{"a"}, {"b"}},
			k:       60,
			weights: []float64{1.0, 2.0, 99.0},
			want:    []string{"b", "a"},
		},
		{
			name:    "missing weights default to 1.0",
			lists:   [][]string{{"a"}, {"b"}, {"c"}},
			k:       60,
			weights: []float64{3.0},
			// a: 3/61 = 0.049180; b: 1/61; c: 1/61 -> b before c by key
			want: []string{"a", "b", "c"},
		},
		{
			name:  "duplicates inside a list count once at best rank",
			lists: [][]string{{"a", "a", "b", "a"}},
			k:     60,
			// a: 1/61 (rank 1 only); b: 1/62 -> b keeps rank 2, not rank 3
			want: []string{"a", "b"},
		},
		{
			name:  "non-positive k falls back to 60",
			lists: [][]string{{"a", "b"}},
			k:     0,
			want:  []string{"a", "b"},
		},
		{
			name:  "negative k falls back to 60",
			lists: [][]string{{"a", "b"}},
			k:     -10,
			want:  []string{"a", "b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := keysOf(RRF(tt.lists, tt.k, tt.weights))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("RRF() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRRFScoreValues(t *testing.T) {
	// Guard the exact arithmetic, not just the ordering: the score must be
	// the sum of weight/(k+rank) with 1-based ranks, matching the SQL fusion
	// already used for heading search.
	got := RRF([][]string{{"a", "b"}, {"b", "a"}}, 60, []float64{1.0, 2.0})

	want := map[string]float64{
		"a": 1.0/61.0 + 2.0/62.0,
		"b": 1.0/62.0 + 2.0/61.0,
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2", len(got))
	}
	for _, s := range got {
		if math.Abs(s.Score-want[s.Key]) > 1e-12 {
			t.Errorf("score for %q = %v, want %v", s.Key, s.Score, want[s.Key])
		}
	}
	// b carries the heavier source at rank 1, so it must lead.
	if got[0].Key != "b" {
		t.Errorf("leader = %q, want \"b\"", got[0].Key)
	}
}

func TestRRFNonPositiveKEqualsDefault(t *testing.T) {
	lists := [][]string{{"a", "b", "c"}, {"c", "a"}}
	ref := RRF(lists, DefaultK, nil)
	for _, k := range []float64{0, -1, -1000} {
		if got := RRF(lists, k, nil); !reflect.DeepEqual(got, ref) {
			t.Errorf("RRF(k=%v) = %v, want same as k=60: %v", k, got, ref)
		}
	}
}

func TestRRFDeterministic(t *testing.T) {
	// Map iteration in Go is randomized; 100 runs of the same input must still
	// produce byte-identical output, including the tie-broken tail.
	lists := [][]string{
		{"doc-a", "doc-b", "doc-c", "doc-d", "doc-e"},
		{"doc-e", "doc-d", "doc-c", "doc-b", "doc-a"},
		{"doc-c", "doc-f", "doc-g", "doc-a", "doc-h"},
	}

	first := RRF(lists, 60, []float64{1.0, 1.0, 1.0})
	for i := 0; i < 100; i++ {
		got := RRF(lists, 60, []float64{1.0, 1.0, 1.0})
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs:\n got %v\nwant %v", i, got, first)
		}
	}

	// And every fully-tied group must sit in lexicographic order.
	for i := 1; i < len(first); i++ {
		if first[i-1].Score == first[i].Score && first[i-1].Key > first[i].Key {
			t.Errorf("tie at %d not lexicographic: %q before %q",
				i, first[i-1].Key, first[i].Key)
		}
	}
}

func TestRRFDescendingScores(t *testing.T) {
	got := RRF([][]string{
		{"a", "b", "c"},
		{"b", "c"},
		{"c"},
	}, 60, nil)

	for i := 1; i < len(got); i++ {
		if got[i-1].Score < got[i].Score {
			t.Fatalf("scores not descending at %d: %v", i, got)
		}
	}
}

func TestRRFResultNeverNil(t *testing.T) {
	for _, lists := range [][][]string{nil, {}, {{}}, {nil, nil}} {
		if got := RRF(lists, 60, nil); got == nil {
			t.Errorf("RRF(%v) returned nil, want empty slice", lists)
		}
	}
}

func TestDedupeByFirst(t *testing.T) {
	tests := []struct {
		name string
		keys []string
		want []string
	}{
		{name: "nil input", keys: nil, want: []string{}},
		{name: "empty input", keys: []string{}, want: []string{}},
		{name: "no duplicates", keys: []string{"a", "b", "c"}, want: []string{"a", "b", "c"}},
		{name: "all identical", keys: []string{"a", "a", "a"}, want: []string{"a"}},
		{
			name: "keeps first occurrence order",
			keys: []string{"b", "a", "b", "c", "a", "c", "b"},
			want: []string{"b", "a", "c"},
		},
		{
			name: "empty string is a normal key",
			keys: []string{"", "a", "", "b"},
			want: []string{"", "a", "b"},
		},
		{
			name: "chunk keys collapsing to documents",
			keys: []string{"docs/a.md", "docs/a.md", "docs/b.md", "docs/a.md", "docs/c.md"},
			want: []string{"docs/a.md", "docs/b.md", "docs/c.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DedupeByFirst(tt.keys)
			if got == nil {
				t.Fatal("DedupeByFirst returned nil, want empty slice")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DedupeByFirst(%v) = %v, want %v", tt.keys, got, tt.want)
			}
		})
	}
}

func TestDedupeByFirstDoesNotMutateInput(t *testing.T) {
	in := []string{"a", "b", "a", "c"}
	snapshot := append([]string(nil), in...)
	_ = DedupeByFirst(in)
	if !reflect.DeepEqual(in, snapshot) {
		t.Errorf("input mutated: %v, want %v", in, snapshot)
	}
}
