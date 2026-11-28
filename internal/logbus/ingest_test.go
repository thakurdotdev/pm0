package logbus

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// routeState is everything observable about a route after ingest.
type routeState struct {
	entries         []Entry
	seq             uint64
	evicted, trunc  uint64
	evRep, truncRep int
}

func ingestVia(opts Options, batches [][]byte, tailOnly bool) routeState {
	var st routeState
	opts.OnDrop = func(kind string, _ Stream, n int) {
		switch kind {
		case "evicted":
			st.evRep += n
		case "truncated":
			st.truncRep += n
		}
	}
	r := NewRoute(opts) // no paths: no pumps
	at := time.Unix(1700000000, 0)
	for _, b := range batches {
		if tailOnly {
			r.ingest(b, Stdout, at)
		} else {
			lines, _, _ := SplitCompleteConsumed(b)
			r.appendLines(lines, Stdout, at)
		}
	}
	st.entries = r.BacklogAll(true)
	r.mu.Lock()
	st.seq, st.evicted, st.trunc = r.seq, r.evicted, r.truncated
	r.mu.Unlock()
	r.Close()
	return st
}

// The tail-only path must be indistinguishable from pushing every line:
// same ring contents and Seqs, same counters, same OnDrop totals.
func TestIngestTailMatchesFullPush(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 3000; iter++ {
		opts := Options{
			RingLines:    1 + rng.Intn(40),
			RingBytes:    int64(1 + rng.Intn(600)),
			MaxLineBytes: 1 + rng.Intn(60),
		}
		var batches [][]byte
		for b := 0; b < 1+rng.Intn(4); b++ {
			var buf bytes.Buffer
			for l := 0; l < rng.Intn(120); l++ {
				if rng.Intn(4) == 0 && l > 0 {
					buf.WriteString("dup-line") // consecutive duplicates share strings
				} else {
					buf.WriteString(strings.Repeat(string(rune('a'+rng.Intn(26))), rng.Intn(90)))
				}
				buf.WriteByte('\n')
			}
			batches = append(batches, buf.Bytes())
		}
		want := ingestVia(opts, batches, false)
		got := ingestVia(opts, batches, true)
		if len(got.entries) != len(want.entries) {
			t.Fatalf("iter %d opts %+v: ring len %d, want %d", iter, opts, len(got.entries), len(want.entries))
		}
		for i := range want.entries {
			g, w := got.entries[i], want.entries[i]
			if g.Data != w.Data || g.Seq != w.Seq || g.Stream != w.Stream {
				t.Fatalf("iter %d entry %d: got {%q seq %d}, want {%q seq %d}", iter, i, g.Data, g.Seq, w.Data, w.Seq)
			}
		}
		if got.seq != want.seq || got.evicted != want.evicted || got.trunc != want.trunc ||
			got.evRep != want.evRep || got.truncRep != want.truncRep {
			t.Fatalf("iter %d counters: got %+v want %+v", iter,
				[]any{got.seq, got.evicted, got.trunc, got.evRep, got.truncRep},
				[]any{want.seq, want.evicted, want.trunc, want.evRep, want.truncRep})
		}
	}
}

// With a subscriber attached every line is still delivered live.
func TestIngestWithSubscriberDeliversAll(t *testing.T) {
	r := NewRoute(Options{RingLines: 4, SubBuffer: 64})
	defer r.Close()
	sub := r.Subscribe()
	r.ingest([]byte("a\nb\nc\nd\ne\nf\ng\nh\n"), Stdout, time.Now())
	var got []string
	for len(got) < 8 {
		got = append(got, (<-sub.C()).Data)
	}
	if strings.Join(got, "") != "abcdefgh" {
		t.Fatalf("live delivery: %v", got)
	}
	if n := len(r.BacklogAll(true)); n != 4 {
		t.Fatalf("ring holds %d, want 4", n)
	}
}

// floodChunk is a realistic flood batch: ~10 MiB of ~120-byte lines.
func floodChunk() []byte {
	var buf bytes.Buffer
	for i := 0; buf.Len() < 10<<20; i++ {
		buf.WriteString("2026-11-28T10:00:00.000Z info request handled path=/api/v1/items/")
		buf.WriteString(strings.Repeat("x", i%40))
		buf.WriteString(" status=200 dur=1.2ms\n")
	}
	return buf.Bytes()
}

// BenchmarkIngestFullSplit is the previous pump path (every line becomes a
// string, then the ring evicts all but the tail).
func BenchmarkIngestFullSplit(b *testing.B) {
	chunk := floodChunk()
	r := NewRoute(Options{})
	defer r.Close()
	b.SetBytes(int64(len(chunk)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lines, _, _ := SplitCompleteConsumed(chunk)
		r.appendLines(lines, Stdout, time.Now())
	}
}

// BenchmarkIngestTailOnly is the no-subscriber pump path.
func BenchmarkIngestTailOnly(b *testing.B) {
	chunk := floodChunk()
	r := NewRoute(Options{})
	defer r.Close()
	b.SetBytes(int64(len(chunk)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.ingest(chunk, Stdout, time.Now())
	}
}
