package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

const (
	repositories = "/installation/repositories?per_page=100"
	queuedRuns   = "/repos/lcp/app/actions/runs?per_page=50&status=queued"
	activeRuns   = "/repos/lcp/app/actions/runs?per_page=50&status=in_progress"
	runJobs      = "/repos/lcp/app/actions/runs/7/jobs?per_page=100"
)

func scheduled(t *testing.T, a *app) {
	t.Helper()
	if err := a.handle(context.Background(), events.CloudWatchEvent{DetailType: "Scheduled Event"}); err != nil {
		t.Fatal(err)
	}
}

func TestPullQueuesJobsAndGrowsTheGroup(t *testing.T) {
	a, store, group, github := ec2TestApp(t, nil)
	// The stub has no reply for the last two repositories, which must be skipped.
	github.replies[repositories] = `{"repositories":[
		{"id":2,"full_name":"other/repo"},{"id":3,"full_name":"lcp/old","archived":true},{"id":1,"full_name":"LCP/App"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[]}`
	github.replies[activeRuns] = `{"workflow_runs":[]}`
	scheduled(t, a)
	if len(group.resized) != 0 || len(store.created) != 0 {
		t.Fatalf("resized to %v for %v without a job", group.resized, store.created)
	}

	// The run is listed twice when its status changes between the requests.
	github.replies[queuedRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[activeRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[runJobs] = `{"jobs":[
		{"id":23,"run_id":7,"run_attempt":1,"status":"queued","labels":["LCP-Ubuntu-24.04"]},
		{"id":21,"run_id":7,"run_attempt":1,"status":"queued","labels":["self-hosted","lcp-ubuntu-latest"]},
		{"id":22,"run_id":7,"run_attempt":1,"status":"queued","labels":["ubuntu-latest"]},
		{"id":20,"run_id":7,"run_attempt":1,"status":"in_progress","labels":["lcp-ubuntu-latest"],"runner_name":"ec2-` + testInstance + `-0123456789ab"}]}`
	group.desired = 1 // runs job 20
	scheduled(t, a)
	if len(store.created) != 2 || store.created[0].JobID != 21 || store.created[1].JobID != 23 || !slices.Equal(group.resized, []int32{3}) {
		t.Fatalf("queued %+v, resized to %v", store.created, group.resized)
	}
	if j := store.created[1]; j.ID != "lcp/23" || j.Profile != "lcp-ubuntu-24.04" || j.Repository != "lcp/app" || j.RepoID != 1 || j.Pending != pendingLaunch {
		t.Fatalf("unexpected request %+v", j)
	}

	// Known jobs are not queued again, but still replace a missing instance.
	store.pending = store.created
	group.desired = 2
	scheduled(t, a)
	if len(store.created) != 2 || group.desired != 3 {
		t.Fatalf("queued %d requests, capacity %d", len(store.created), group.desired)
	}

	// Jobs read before a GitHub failure are still served.
	delete(github.replies, activeRuns)
	group.desired = 0
	scheduled(t, a)
	if group.desired != 3 {
		t.Fatalf("a partial failure must not stop the start: capacity %d", group.desired)
	}
}

func TestSpotInterruptionRunsTheJobAgain(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{2: "queued"})
	ctx := context.Background()
	github.replies[repositories] = `{"repositories":[{"id":1,"full_name":"lcp/app"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[]}`
	github.replies[activeRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[runJobs] = `{"jobs":[
		{"id":1,"run_id":7,"run_attempt":1,"status":"in_progress","runner_name":"ec2-` + testInstance + `-0123456789ab"},
		{"id":3,"run_id":7,"run_attempt":1,"status":"completed","conclusion":"success","runner_name":"ec2-` + testInstance + `-0123456789ac"},
		{"id":4,"run_id":7,"run_attempt":1,"status":"in_progress","runner_name":"ec2-i-0fedcba9876543210-0123456789ab"}]}`
	scheduled(t, a)
	if len(store.created) != 0 {
		t.Fatalf("a healthy instance planned a re-run: %v", store.created)
	}

	// The notice alone must find the job, while it is still running.
	notice := events.CloudWatchEvent{
		DetailType: "EC2 Spot Instance Interruption Warning",
		Detail:     json.RawMessage(`{"instance-id":"` + testInstance + `"}`),
	}
	if err := a.handle(ctx, notice); err != nil || store.reclaimed != testInstance {
		t.Fatalf("notice not recorded: %v %q", err, store.reclaimed)
	}
	if len(store.created) != 1 || store.created[0].JobID != 1 || store.created[0].Pending != pendingRerun {
		t.Fatalf("planned %+v, want only the running job of the instance", store.created)
	}

	const jobPath, runPath = "/repos/lcp/app/actions/jobs/1", "/repos/lcp/app/actions/runs/7"
	for _, test := range []struct {
		name, job, run   string
		attempt          int64
		reruns, finished int
	}{
		{"job still running", `{"status":"in_progress"}`, ``, 1, 0, 0},
		{"job ended in time", `{"status":"completed","conclusion":"success"}`, ``, 1, 0, 1},
		{"run still active", `{"status":"completed","conclusion":"failure"}`, `{"status":"in_progress","run_attempt":1}`, 1, 0, 0},
		{"run already restarted", `{"status":"completed","conclusion":"failure"}`, `{"status":"completed","run_attempt":2}`, 1, 0, 1},
		{"last attempt", `{"status":"completed","conclusion":"failure"}`, `{"status":"completed","run_attempt":3}`, maxRerunAttempt, 0, 1},
		{"job lost", `{"status":"completed","conclusion":"cancelled"}`, `{"status":"completed","run_attempt":1}`, 1, 1, 1},
	} {
		github.replies[jobPath], github.replies[runPath] = test.job, test.run
		github.reruns, store.finished = 0, 0
		j := store.created[0]
		j.Attempt = test.attempt
		if err := a.rerun(ctx, j); err != nil || github.reruns != test.reruns || store.finished != test.finished {
			t.Errorf("%s: err=%v reruns=%d finished=%d", test.name, err, github.reruns, store.finished)
		}
	}

	// The reclaimed instance leaves without taking the next job.
	store.pending = []job{a.testJob(t, 2, "lcp-ubuntu-latest")}
	got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance})
	if err != nil || got != (ec2Response{Draining: true}) || len(group.terminated) != 1 {
		t.Fatalf("reclaimed instance got %+v err=%v", got, err)
	}
}
