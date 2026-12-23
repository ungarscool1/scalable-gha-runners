package main

import (
	"context"
	"testing"
)

func TestPlanBackfill(t *testing.T) {
	queued := []queuedJob{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	for _, tc := range []struct{ capacity, limit, want int }{
		{0, 8, 4}, {1, 8, 3}, {4, 8, 0}, {9, 8, 0}, {0, 2, 2},
	} {
		if got := len(planBackfill(queued, tc.capacity, tc.limit)); got != tc.want {
			t.Errorf("capacity %d limit %d: got %d, want %d", tc.capacity, tc.limit, got, tc.want)
		}
	}
	if planBackfill(nil, 0, 8) != nil {
		t.Error("an empty queue needs no runner")
	}
}

func (s recordJobs) rememberCallback(context.Context, string) error { return nil }
