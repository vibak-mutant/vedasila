package indexer

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestNextBackoff verifies the exponential ladder for the heading worker.
// The progression must be 5s → 10s → 30s → 60s, capped at 60s on subsequent
// failures. This invariant matters because the worker uses the returned
// duration to drive a time.Timer.Reset between ticks.
func TestNextBackoff(t *testing.T) {
	cases := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"from initial 5s -> 10s", 5 * time.Second, 10 * time.Second},
		{"from 10s -> 30s", 10 * time.Second, 30 * time.Second},
		{"from 30s -> 60s", 30 * time.Second, 60 * time.Second},
		{"from 60s stays at 60s", 60 * time.Second, 60 * time.Second},
		// Defensive: anything above the cap also stays at the cap.
		{"from 5min stays at 60s", 5 * time.Minute, 60 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nextBackoff(tc.in)
			if got != tc.want {
				t.Fatalf("nextBackoff(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestStartShutdown verifies that Start() returns promptly after its
// context is cancelled. We don't need a real store/embedder for this
// because the first tick fires after headingWorkerInitialInterval (5s)
// and we cancel well before that — Start() must observe ctx.Done()
// in its select and return, whether the cancel lands before or after the
// goroutine reaches the select.
func TestStartShutdown(t *testing.T) {
	w := &HeadingWorker{} // nil deps OK: no tick will fire before cancel
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		w.Start(ctx)
		close(done)
	}()

	cancel()

	select {
	case <-done:
		// ok
	case <-time.After(100 * time.Millisecond):
		t.Fatal("HeadingWorker.Start did not return within 100ms after ctx cancel")
	}
}

// TestTruncateAtRuneBoundary verifies that truncation never produces invalid
// UTF-8 by walking back to the last rune-start byte. This matters for Cyrillic
// (2-byte runes) and emoji (up to 4-byte runes) heading paths — a naive byte
// slice at headingTextLimit can split a rune mid-byte.
func TestTruncateAtRuneBoundary(t *testing.T) {
	t.Run("ASCII below limit returns unchanged", func(t *testing.T) {
		got := truncateAtRuneBoundary("abcdefgh", 100)
		if got != "abcdefgh" {
			t.Errorf("got %q, want %q", got, "abcdefgh")
		}
	})

	t.Run("ASCII at exact limit returns unchanged", func(t *testing.T) {
		got := truncateAtRuneBoundary("abcdefgh", 8)
		if got != "abcdefgh" {
			t.Errorf("got %q, want %q", got, "abcdefgh")
		}
	})

	t.Run("ASCII over limit truncates cleanly", func(t *testing.T) {
		got := truncateAtRuneBoundary("abcdefgh", 4)
		if got != "abcd" {
			t.Errorf("got %q, want %q", got, "abcd")
		}
	})

	t.Run("two-byte character walks back to rune boundary", func(t *testing.T) {
		// Each "é" is 2 bytes in UTF-8. 100 runes = 200 bytes.
		long := strings.Repeat("é", 100)
		// Cap=5 lands inside the 3rd rune (rune 1: bytes 0-1, rune 2: 2-3,
		// rune 3: 4-5). Cut walks back to byte 4 — the rune-start of the
		// 3rd rune — giving us 4 bytes = 2 complete runes.
		got := truncateAtRuneBoundary(long, 5)
		if !utf8.ValidString(got) {
			t.Errorf("result %q is not valid UTF-8", got)
		}
		if len(got) > 5 {
			t.Errorf("result length %d exceeds limit 5", len(got))
		}
		if got != "éé" {
			t.Errorf("got %q, want %q", got, "éé")
		}
	})

	t.Run("two-byte character at headingTextLimit boundary stays valid", func(t *testing.T) {
		// Offset the two-byte characters by one so the even limit splits a rune.
		long := "x" + strings.Repeat("é", headingTextLimit/2+1)
		got := truncateAtRuneBoundary(long, headingTextLimit)
		if !utf8.ValidString(got) {
			t.Error("truncation produced invalid UTF-8")
		}
		if len(got) > headingTextLimit {
			t.Errorf("result length %d exceeds limit %d", len(got), headingTextLimit)
		}
	})

	t.Run("emoji 4-byte rune is preserved", func(t *testing.T) {
		// "😀" is 4 bytes (F0 9F 98 80). String of one emoji + ASCII tail.
		s := "ab😀cd" // 2 + 4 + 2 = 8 bytes
		// Cap=5 lands inside the emoji (bytes 2,3,4,5). Walk back to 2.
		got := truncateAtRuneBoundary(s, 5)
		if !utf8.ValidString(got) {
			t.Errorf("result %q is not valid UTF-8", got)
		}
		if got != "ab" {
			t.Errorf("got %q, want %q", got, "ab")
		}
	})

	t.Run("limit zero returns empty string", func(t *testing.T) {
		got := truncateAtRuneBoundary("abc", 0)
		if got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}
