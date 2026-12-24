package main

import "testing"

func TestRouteAllows(t *testing.T) {
	r := route{Repositories: map[string]int64{"me/pinned": 1}, Owners: []string{"my-org"}}
	for _, test := range []struct {
		repo string
		id   int64
		want bool
	}{
		{"me/pinned", 1, true},
		{"me/pinned", 2, false},
		{"my-org/anything", 7, true},
		{"my-org/anything", 0, false},
		{"other/repo", 7, false},
		{"my-org-evil/repo", 7, false},
	} {
		if got := r.allows(test.repo, test.id); got != test.want {
			t.Errorf("allows(%q, %d) = %v", test.repo, test.id, got)
		}
	}
}

func TestDefaultProfile(t *testing.T) {
	a := app{configuration: configuration{Profiles: map[string]profile{
		"lcp-ubuntu": {Labels: []string{"linux", "lcp-ubuntu", "self-hosted"}},
	}}}
	r := route{Profiles: []string{"lcp-ubuntu"}}
	if _, ok := a.matchProfile(r, []string{"self-hosted"}); ok {
		t.Fatal("a bare self-hosted label matched without default_profile")
	}
	r.DefaultProfile = "lcp-ubuntu"
	for _, test := range []struct {
		labels []string
		want   bool
	}{
		{[]string{"self-hosted"}, true},
		{[]string{"Self-Hosted", "linux"}, true},
		{[]string{"self-hosted", "gpu"}, false},
		{[]string{"ubuntu-24.04"}, false},
		{[]string{"self-hosted", "lcp-ubuntu"}, true},
	} {
		p, ok := a.matchProfile(r, test.labels)
		if ok != test.want || (ok && p.Name != "lcp-ubuntu") {
			t.Errorf("matchProfile(%v) = %q, %v", test.labels, p.Name, ok)
		}
	}
}
