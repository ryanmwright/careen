// Package flakelock reads flake.lock files and says how two of them differ.
package flakelock

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"
)

// Pin is what an input is locked to.
type Pin struct {
	// Revision is the commit, empty for an input that isn't a repository.
	Revision     string    `json:"revision,omitempty"`
	NarHash      string    `json:"narHash,omitempty"`
	LastModified time.Time `json:"lastModified,omitzero"`
}

// String is the pin as a person reads it: a short commit or hash.
func (p *Pin) String() string {
	switch {
	case p == nil:
		return "none"
	case p.Revision != "":
		return p.Revision[:min(7, len(p.Revision))]
	case p.NarHash != "":
		return p.NarHash[:min(14, len(p.NarHash))]
	}
	return "unpinned"
}

func (p Pin) same(o Pin) bool {
	if p.Revision != "" || o.Revision != "" {
		return p.Revision == o.Revision
	}
	return p.NarHash == o.NarHash
}

// Change is one input that differs between two locks. From is nil for an
// input that was added, To for one that was removed.
type Change struct {
	// Input is the path to it: "nixpkgs", or "home-manager/nixpkgs" for an
	// input of an input.
	Input string `json:"input"`
	From  *Pin   `json:"from,omitempty"`
	To    *Pin   `json:"to,omitempty"`
}

func (c Change) String() string {
	s := fmt.Sprintf("%s: %s → %s", c.Input, c.From, c.To)
	if c.From != nil && c.To != nil && !c.From.LastModified.IsZero() && !c.To.LastModified.IsZero() {
		s += fmt.Sprintf(" (%s → %s)", c.From.LastModified.Format(time.DateOnly), c.To.LastModified.Format(time.DateOnly))
	}
	return s
}

// Parse returns the pin of every input in a flake.lock, by input path.
// Inputs that follow another are left out: they have no pin of their own.
func Parse(b []byte) (map[string]Pin, error) {
	var lock struct {
		Root  string `json:"root"`
		Nodes map[string]struct {
			Inputs map[string]json.RawMessage `json:"inputs"`
			Locked struct {
				Rev          string `json:"rev"`
				NarHash      string `json:"narHash"`
				LastModified int64  `json:"lastModified"`
			} `json:"locked"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, fmt.Errorf("parsing flake.lock: %w", err)
	}
	if _, ok := lock.Nodes[lock.Root]; !ok {
		return nil, fmt.Errorf("parsing flake.lock: no root node %q", lock.Root)
	}
	pins := map[string]Pin{}
	var walk func(node, path string)
	walk = func(node, path string) {
		for name, raw := range lock.Nodes[node].Inputs {
			var key string
			if json.Unmarshal(raw, &key) != nil {
				continue // a list: it follows another input
			}
			l := lock.Nodes[key].Locked
			pin := Pin{Revision: l.Rev, NarHash: l.NarHash}
			if l.LastModified != 0 {
				pin.LastModified = time.Unix(l.LastModified, 0).UTC()
			}
			pins[path+name] = pin
			walk(key, path+name+"/")
		}
	}
	walk(lock.Root, "")
	return pins, nil
}

// Diff lists the inputs that differ between two parsed locks, by name.
func Diff(from, to map[string]Pin) []Change {
	names := map[string]bool{}
	for n := range from {
		names[n] = true
	}
	for n := range to {
		names[n] = true
	}
	changes := []Change{}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		a, inFrom := from[n]
		b, inTo := to[n]
		if inFrom && inTo && a.same(b) {
			continue
		}
		c := Change{Input: n}
		if inFrom {
			c.From = &a
		}
		if inTo {
			c.To = &b
		}
		changes = append(changes, c)
	}
	return changes
}
