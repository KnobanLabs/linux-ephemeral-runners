package main

import (
	"slices"
	"testing"

	"github.com/actions/scaleset"
)

// A pool with labels registers them alone, so its name isn't one of them; a
// pool without labels registers its name. A scale set registered the old
// way, with the name added, differs and is brought into line at start.
func TestScaleSetLabels(t *testing.T) {
	label := func(names ...string) []scaleset.Label {
		out := make([]scaleset.Label, len(names))
		for i, n := range names {
			out[i] = scaleset.Label{Name: n}
		}
		return out
	}
	for _, c := range []struct {
		name     string
		pool     Pool
		want     []string
		existing []scaleset.Label // what GitHub holds
		update   bool
	}{
		{"no labels: the name", Pool{Name: "kvm-ubuntu-x64"}, []string{"kvm-ubuntu-x64"}, label("kvm-ubuntu-x64"), false},
		{"labels alone", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}}, []string{"acme-small"}, label("acme-small"), false},
		{"several labels", Pool{Name: "acme-large-7c1e", Labels: []string{"acme-large", "acme-default"}},
			[]string{"acme-default", "acme-large"}, label("acme-default", "acme-large"), false},
		{"the name listed as a label stays", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small-7c1e", "acme-small"}},
			[]string{"acme-small", "acme-small-7c1e"}, label("acme-small-7c1e", "acme-small"), false},
		{"registered with the name too: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-small-7c1e", "acme-small"), true},
		{"labels changed: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-tiny"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := scaleSetLabels(c.pool)
			if names := labelNames(got); !slices.Equal(names, c.want) {
				t.Fatalf("labels = %v, want %v", names, c.want)
			}
			if update := !sameLabels(c.existing, got); update != c.update {
				t.Fatalf("update = %v, want %v", update, c.update)
			}
		})
	}
}
