package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// recreateHold is how long after re-creating a pool's scale set the
// controller refuses to re-create it again.
const recreateHold = time.Hour

// errRecreateHeld means a re-create was refused by the guard in
// state_dir/recreated/. Starting again changes nothing until the operator
// acts or the hold runs out, so it exits like errLabelsNotKept.
var errRecreateHeld = errors.New("re-create held")

// recreateGuard keeps a record of each pool's last re-create in dir
// (state_dir/recreated/), so the controller itself, whatever restarts it,
// deletes a scale set at most once an hour, and not at all after GitHub
// failed to keep its labels:
//
//	<deployment>-<pool>          the last re-create
//	<deployment>-<pool>.blocked  a create whose labels GitHub didn't keep
type recreateGuard struct {
	dir        string
	deployment string
	now        func() time.Time
}

type recreateRecord struct {
	Time   time.Time `json:"time"`
	ID     int       `json:"id"`
	Labels []string  `json:"labels"`
}

func (g recreateGuard) path(pool string) string {
	return filepath.Join(g.dir, g.deployment+"-"+pool)
}

func (g recreateGuard) read(path string) (*recreateRecord, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r recreateRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return &r, nil
}

// check returns an errRecreateHeld error if pool's set may not be re-created
// for labels want now. A block for other labels than want is a label
// change, which clears it.
func (g recreateGuard) check(pool string, want []string) error {
	path := g.path(pool)
	blocked, err := g.read(path + ".blocked")
	if err != nil {
		return err
	}
	if blocked != nil {
		if sameLabelNames(blocked.Labels, want) {
			return fmt.Errorf("%w: scale set %q's labels weren't kept when it was created at %s; remove %s to allow another re-create",
				errRecreateHeld, pool, blocked.Time.UTC().Format(time.RFC3339), path+".blocked")
		}
		if err := os.Remove(path + ".blocked"); err != nil {
			return err
		}
	}
	last, err := g.read(path)
	if err != nil {
		return err
	}
	if last != nil && g.now().Sub(last.Time) < recreateHold {
		return fmt.Errorf("%w: scale set %q was re-created at %s; remove %s to allow another re-create",
			errRecreateHeld, pool, last.Time.UTC().Format(time.RFC3339), path)
	}
	return nil
}

// recreated records a re-create, and clears any block.
func (g recreateGuard) recreated(pool string, id int, labels []string) error {
	if err := g.write(g.path(pool), id, labels); err != nil {
		return err
	}
	err := os.Remove(g.path(pool) + ".blocked")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// block records that GitHub didn't keep labels on a set it created.
func (g recreateGuard) block(pool string, id int, labels []string) error {
	return g.write(g.path(pool)+".blocked", id, labels)
}

// write writes a record whole or not at all.
func (g recreateGuard) write(path string, id int, labels []string) error {
	if err := os.MkdirAll(g.dir, 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(recreateRecord{Time: g.now().UTC(), ID: id, Labels: labels})
	if err != nil {
		return err
	}
	err = os.WriteFile(path+".new", append(data, '\n'), 0o640)
	if err == nil {
		err = os.Rename(path+".new", path)
	}
	if err != nil {
		_ = os.Remove(path + ".new")
	}
	return err
}

// state is what check says of pool's records.
func (g recreateGuard) state(pool string) []any {
	var attrs []any
	path := g.path(pool)
	if r, err := g.read(path + ".blocked"); err != nil {
		attrs = append(attrs, slog.Any("recreateRecordError", err))
	} else if r != nil {
		attrs = append(attrs, slog.String("recreateBlocked", path+".blocked"))
	}
	if r, err := g.read(path); err != nil {
		attrs = append(attrs, slog.Any("recreateRecordError", err))
	} else if r != nil {
		attrs = append(attrs, slog.Time("recreatedAt", r.Time))
		if left := recreateHold - g.now().Sub(r.Time); left > 0 {
			attrs = append(attrs, slog.Duration("recreateHeldFor", left.Round(time.Second)))
		}
	}
	return attrs
}

// sameLabelNames compares label names ignoring case and order, as runs-on
// matches them.
func sameLabelNames(a, b []string) bool {
	return slices.Equal(sortedLower(a), sortedLower(b))
}

func sortedLower(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.ToLower(n)
	}
	slices.Sort(out)
	return out
}
