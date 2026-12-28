package store

import "testing"

// Two instances on one database see the clears of each other.
func TestPgClearMarkerIsShared(t *testing.T) {
	first, ctx := newSchemaTestStore(t)
	second := NewPgvectorStore(first.pool)
	usable := func(want bool) {
		t.Helper()
		if got, err := Usable(ctx, second, true); err != nil || got != want {
			t.Fatalf("usable %v %v, want %v", got, err, want)
		}
	}
	state := func(wantCleared, wantRebuilt int64) {
		t.Helper()
		cleared, rebuilt, err := second.ClearState(ctx)
		if err != nil || cleared != wantCleared || rebuilt != wantRebuilt {
			t.Fatalf("state %d %d %v, want %d %d", cleared, rebuilt, err, wantCleared, wantRebuilt)
		}
	}
	mark := func(cleared int64) {
		t.Helper()
		if err := second.MarkRebuilt(ctx, cleared); err != nil {
			t.Fatal(err)
		}
	}
	state(0, 0)
	usable(true)
	for range 2 {
		if err := first.Clear(ctx); err != nil {
			t.Fatal(err)
		}
	}
	usable(false)
	mark(1) // a late result of the first clear
	state(2, 0)
	mark(2)
	state(2, 2)
	usable(true)
	mark(1)
	state(2, 2)
}
