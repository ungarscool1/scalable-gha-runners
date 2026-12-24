package main

import "testing"

func TestPlanBackfill(t *testing.T) {
	queued := []queuedJob{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	got := planBackfill(queued, map[int64]bool{1: true, 3: true, 9: true}, 8)
	if len(got) != 2 || got[0].ID != 2 || got[1].ID != 4 {
		t.Errorf("planned %v, want the jobs without a request", got)
	}
	if got := planBackfill(queued, nil, 3); len(got) != 3 {
		t.Errorf("limit ignored: %v", got)
	}
}
