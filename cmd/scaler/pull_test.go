package main

import (
	"context"
	"encoding/json"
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

func TestPullQueuesJobsAndWakesTheGroup(t *testing.T) {
	a, store, group, github := ec2TestApp(t, nil)
	// The stub has no reply for the last two repositories, which must be skipped.
	github.replies[repositories] = `{"repositories":[
		{"id":2,"full_name":"other/repo"},{"id":3,"full_name":"lcp/old","archived":true},{"id":1,"full_name":"LCP/App"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[]}`
	github.replies[activeRuns] = `{"workflow_runs":[]}`
	scheduled(t, a)
	if group.woken != 0 || len(store.created) != 0 {
		t.Fatalf("woken %d times for %v without a job", group.woken, store.created)
	}

	// The run is listed twice when its status changes between the requests.
	github.replies[queuedRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[activeRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[runJobs] = `{"jobs":[
		{"id":23,"run_id":7,"run_attempt":1,"status":"queued","labels":["LCP-Ubuntu-24.04"]},
		{"id":21,"run_id":7,"run_attempt":1,"status":"queued","labels":["self-hosted","lcp-ubuntu-latest"]},
		{"id":22,"run_id":7,"run_attempt":1,"status":"queued","labels":["ubuntu-latest"]},
		{"id":20,"run_id":7,"run_attempt":1,"status":"in_progress","labels":["lcp-ubuntu-latest"],"runner_name":"ec2-` + testInstance + `-0123456789ab"}]}`
	scheduled(t, a)
	if len(store.created) != 2 || store.created[0].JobID != 21 || store.created[1].JobID != 23 || group.woken != 1 {
		t.Fatalf("queued %+v, woken %d times", store.created, group.woken)
	}
	if j := store.created[1]; j.Profile.Image != "registry/runner:ubuntu-24.04" || j.Repository != "lcp/app" || j.RepoID != 1 || j.Pending != pendingLaunch {
		t.Fatalf("unexpected request %+v", j)
	}

	// Known jobs are not queued again, but still wake a missing instance.
	store.pending = store.created
	scheduled(t, a)
	if len(store.created) != 2 || group.woken != 2 {
		t.Fatalf("queued %d requests, woken %d times", len(store.created), group.woken)
	}

	// Jobs read before a GitHub failure are still served.
	delete(github.replies, activeRuns)
	scheduled(t, a)
	if group.woken != 3 {
		t.Fatalf("a partial failure must not stop the wake-up: woken %d times", group.woken)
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
		github.reruns, store.finished = 0, nil
		j := store.created[0]
		j.Attempt = test.attempt
		if err := a.rerun(ctx, j); err != nil || github.reruns != test.reruns || len(store.finished) != test.finished {
			t.Errorf("%s: err=%v reruns=%d finished=%d", test.name, err, github.reruns, len(store.finished))
		}
	}

	// The reclaimed instance leaves without taking the next job.
	store.pending = []job{a.testJob(t, 2, "lcp-ubuntu-latest")}
	got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance})
	if err != nil || got != (ec2Response{Draining: true}) || len(group.terminated) != 1 {
		t.Fatalf("reclaimed instance got %+v err=%v", got, err)
	}
}
