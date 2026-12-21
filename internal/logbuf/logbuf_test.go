package logbuf

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
)

func TestBufferBeforeAndSincePagination(t *testing.T) {
	buf := NewBuffer(6)
	h := NewHandler(buf, slog.NewTextHandler(io.Discard, nil), slog.LevelDebug)
	logger := slog.New(h).With("component", "gateway")

	// Push 10 entries into a capacity-6 ring so start wraps around.
	for i := 1; i <= 10; i++ {
		if i%2 == 0 {
			logger.Info("Handled Request", "account", "Main", "step", i)
		} else {
			logger.Debug("debug noise", "account", "Main", "step", i)
		}
	}

	// Kept seqs are 5..10; info+ seqs are 6, 8, 10.
	infoFilter := Filter{MinLevel: slog.LevelInfo}
	page1 := buf.Before(0, infoFilter, 2)
	if got := seqsOf(page1); !slices.Equal(got, []int64{8, 10}) {
		t.Fatalf("Before(0, limit=2) seqs = %v, want [8 10]", got)
	}
	page2 := buf.Before(page1[0].Seq, infoFilter, 2)
	if got := seqsOf(page2); !slices.Equal(got, []int64{6}) {
		t.Fatalf("Before(8, limit=2) seqs = %v, want [6]", got)
	}
	if page3 := buf.Before(page2[0].Seq, infoFilter, 2); len(page3) != 0 {
		t.Fatalf("Before(6, limit=2) = %+v, want empty", page3)
	}

	since := buf.Since(6, infoFilter, 1)
	if got := seqsOf(since); !slices.Equal(got, []int64{10}) {
		t.Fatalf("Since(6, limit=1) seqs = %v, want [10]", got)
	}

	// Case-insensitive search across message, value, key=value, and non-ASCII text.
	slog.New(h).Warn("配额告警", "account", "主力账号", "session", "S-42")
	for _, q := range []string{"REQUEST", "step=10", "s-42", "配额", "主力"} {
		if got := buf.Before(0, Filter{MinLevel: slog.LevelDebug, Text: q}, 10); len(got) == 0 {
			t.Errorf("Filter{Text: %q} matched nothing", q)
		}
	}
	if !h.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("handler should enable info")
	}
}

func seqsOf(entries []Entry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.Seq
	}
	return out
}
