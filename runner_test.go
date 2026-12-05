package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A job VM's console log stops at consoleLogMax, however much the guest
// writes, while the writer still takes everything and still sees the needle.
func TestConsoleLogCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var logs bytes.Buffer
	found := make(chan struct{})
	w := &watchWriter{w: f, needle: []byte("Listening for Jobs"), found: found,
		limit: consoleLogMax, log: slog.New(slog.NewTextHandler(&logs, nil))}

	chunk := bytes.Repeat([]byte("x"), 64<<10)
	for written := 0; written < 24<<20; written += len(chunk) {
		if written == 20<<20 {
			// The needle arrives long after the cap, split across writes.
			for _, part := range []string{"\nListening f", "or Jobs\n"} {
				if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
					t.Fatalf("Write past the cap = %d, %v", n, err)
				}
			}
		}
		if n, err := w.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write at %d bytes = %d, %v; want all taken, no error", written, n, err)
		}
	}
	select {
	case <-found:
	default:
		t.Fatal("the needle after the cap was missed")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != consoleLogMax {
		t.Fatalf("console log is %d bytes, want exactly the %d cap", fi.Size(), consoleLogMax)
	}
	data, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(data), consoleLogCapped) {
		t.Fatal("the capped log doesn't end by saying so")
	}
	if n := strings.Count(logs.String(), "reached its cap"); n != 1 {
		t.Fatalf("cap logged %d times, want once:\n%s", n, logs.String())
	}
}

// At the boundary: output that fills the log up to the cap's notice is
// written whole; one byte more caps it.
func TestConsoleLogCapBoundary(t *testing.T) {
	const limit = 200
	room := limit - len(consoleLogCapped)
	for _, c := range []struct {
		write  int
		capped bool
	}{{room - 1, false}, {room, false}, {room + 1, true}, {10 * limit, true}} {
		var out, logs bytes.Buffer
		w := &watchWriter{w: &out, needle: []byte("needle"), found: make(chan struct{}),
			limit: limit, log: slog.New(slog.NewTextHandler(&logs, nil))}
		// Two writes, so the cap can fall inside the second.
		first := min(c.write, 7)
		for _, n := range []int{first, c.write - first} {
			if got, err := w.Write(bytes.Repeat([]byte("y"), n)); got != n || err != nil {
				t.Fatalf("%d bytes: Write = %d, %v", c.write, got, err)
			}
		}
		capped := strings.HasSuffix(out.String(), consoleLogCapped)
		if capped != c.capped || out.Len() > limit || (capped && out.Len() != limit) || (!capped && out.Len() != c.write) {
			t.Errorf("%d bytes: log of %d bytes, capped %v; want capped %v, at most %d", c.write, out.Len(), capped, c.capped, limit)
		}
		if logged := strings.Contains(logs.String(), "reached its cap"); logged != c.capped {
			t.Errorf("%d bytes: cap logged %v", c.write, logged)
		}
	}
}

// An image build's console, which the host parses afterwards, isn't capped.
func TestBuildConsoleNotCapped(t *testing.T) {
	var out bytes.Buffer
	w := &watchWriter{w: &out, needle: []byte("EPH-BUILD-OK"), found: make(chan struct{})}
	big := bytes.Repeat([]byte("z"), consoleLogMax+1)
	if n, err := w.Write(big); n != len(big) || err != nil || out.Len() != len(big) {
		t.Fatalf("Write = %d, %v; wrote %d", n, err, out.Len())
	}
}
