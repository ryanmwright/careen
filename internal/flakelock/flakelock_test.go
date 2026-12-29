package flakelock

import "testing"

const before = `{"root":"root","version":7,"nodes":{
 "root":{"inputs":{"nixpkgs":"nixpkgs","tools":"tools","same":"same","gone":"gone"}},
 "nixpkgs":{"locked":{"rev":"aaaaaaaaaaaa","lastModified":1760000000}},
 "tools":{"inputs":{"nixpkgs":["nixpkgs"],"lib":"lib"},"locked":{"rev":"cccccccccccc"}},
 "lib":{"locked":{"narHash":"sha256-old"}},
 "same":{"locked":{"rev":"dddddddddddd"}},
 "gone":{"locked":{"rev":"eeeeeeeeeeee"}}}}`

const after = `{"root":"root","version":7,"nodes":{
 "root":{"inputs":{"nixpkgs":"nixpkgs_2","tools":"tools","same":"same","new":"new"}},
 "nixpkgs_2":{"locked":{"rev":"bbbbbbbbbbbb","lastModified":1760600000}},
 "tools":{"inputs":{"nixpkgs":["nixpkgs"],"lib":"lib"},"locked":{"rev":"cccccccccccc"}},
 "lib":{"locked":{"narHash":"sha256-new"}},
 "same":{"locked":{"rev":"dddddddddddd"}},
 "new":{"locked":{"rev":"ffffffffffff"}}}}`

func TestDiff(t *testing.T) {
	a, err := Parse([]byte(before))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse([]byte(after))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range Diff(a, b) {
		got = append(got, c.String())
	}
	want := []string{
		"gone: eeeeeee → none",
		"new: none → fffffff",
		"nixpkgs: aaaaaaa → bbbbbbb (2025-10-09 → 2025-10-16)",
		"tools/lib: sha256-old → sha256-new",
	}
	if len(got) != len(want) {
		t.Fatalf("diff = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("change %d = %q, want %q", i, got[i], want[i])
		}
	}
	if d := Diff(a, a); len(d) != 0 {
		t.Errorf("a lock differs from itself: %v", d)
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "{}", "[]"} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("Parse(%q) didn't fail", s)
		}
	}
}
