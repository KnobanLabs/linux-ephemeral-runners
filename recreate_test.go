package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// testGuard is a re-create guard in a temporary state_dir, on the real clock.
func testGuard(t *testing.T) recreateGuard {
	return recreateGuard{dir: t.TempDir(), deployment: "acme", now: time.Now}
}

// A host whose start re-creates a pool's set, then starts again with yet
// other labels (or finds another host has changed them back), deletes
// nothing for an hour: the record in state_dir holds it, whatever restarts
// the controller.
func TestRecreateHeldForAnHour(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10}
	start := func(labels ...string) error {
		f.calls = nil
		_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: labels})
		return err
	}
	if err := start("b"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Minute)
	err := start("c")
	if !errors.Is(err, errRecreateHeld) || !strings.Contains(err.Error(), "was re-created at 2026-01-05T12:00:00Z") {
		t.Fatalf("err = %v, want a hold", err)
	}
	if slices.Contains(f.calls, "delete") {
		t.Fatalf("deleted within the hour: %v", f.calls)
	}
	now = now.Add(31 * time.Minute)
	if err := start("c"); err != nil || !slices.Contains(f.calls, "delete") {
		t.Fatalf("after the hour: %v, calls %v", err, f.calls)
	}
}

// After GitHub didn't keep a set's labels, a second start, by whatever
// supervisor and however late, deletes nothing; a change of labels, or the
// operator removing the record, lets the next one go ahead.
func TestRecreateBlockedAfterLabelsNotKept(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10, nameOnly: true}
	start := func(labels ...string) error {
		f.calls = nil
		_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: labels})
		return err
	}
	if err := start("b"); !errors.Is(err, errLabelsNotKept) {
		t.Fatalf("first start: %v", err)
	}
	if _, err := os.Stat(guard.path("p") + ".blocked"); err != nil {
		t.Fatalf("no block recorded: %v", err)
	}
	// The second start, a day later: held, no delete.
	now = now.Add(24 * time.Hour)
	err := start("b")
	if !errors.Is(err, errRecreateHeld) || !strings.Contains(err.Error(), "weren't kept") {
		t.Fatalf("second start: %v, want a hold", err)
	}
	if !slices.Equal(f.calls, []string{"get"}) {
		t.Fatalf("second start called %v, want only the lookup", f.calls)
	}
	// Other labels: the block no longer applies, and the set is re-created.
	f.nameOnly = false
	if err := start("c"); err != nil || !slices.Contains(f.calls, "delete") {
		t.Fatalf("after a label change: %v, calls %v", err, f.calls)
	}
	if _, err := os.Stat(guard.path("p") + ".blocked"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the block is still there: %v", err)
	}
}

// Removing the record is how the operator allows another re-create.
func TestRecreateRecordRemoved(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	if err := guard.block("p", 11, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if err := guard.check("p", []string{"b"}); !errors.Is(err, errRecreateHeld) {
		t.Fatalf("check = %v, want a hold", err)
	}
	if err := os.Remove(guard.path("p") + ".blocked"); err != nil {
		t.Fatal(err)
	}
	if err := guard.check("p", []string{"b"}); err != nil {
		t.Fatalf("check after removing the record = %v", err)
	}
}

// check shows each record and how long a re-create is still held.
func TestRecreateGuardState(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	state := func() string {
		var out bytes.Buffer
		slog.New(slog.NewTextHandler(&out, nil)).Info("Scale set", guard.state("p")...)
		return out.String()
	}
	if s := state(); strings.Contains(s, "recreate") {
		t.Fatalf("state with no records: %s", s)
	}
	if err := guard.recreated("p", 11, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Minute)
	if s := state(); !strings.Contains(s, "recreatedAt=2026-01-05T12:00:00.000Z") || !strings.Contains(s, "recreateHeldFor=40m0s") {
		t.Fatalf("state after a re-create: %s", s)
	}
	if err := guard.block("p", 12, []string{"c"}); err != nil {
		t.Fatal(err)
	}
	if s := state(); !strings.Contains(s, "recreateBlocked="+guard.path("p")+".blocked") {
		t.Fatalf("state when blocked: %s", s)
	}
	fi, err := os.Stat(guard.path("p"))
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("record mode %v, %v; want 0640", fi.Mode().Perm(), err)
	}
}
