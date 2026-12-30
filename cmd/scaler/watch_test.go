package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

func (s *queueStore) watch(_ context.Context, id string, now int64) (instance, error) {
	i, ok := s.instances[id]
	if !ok {
		i.FirstSeen = now
		s.save(id, i)
	}
	return i, nil
}

func (s *queueStore) recordCall(_ context.Context, id string, now int64, busy bool) (bool, error) {
	i := s.instances[id]
	if slices.Contains(s.retired, id) || i.LastCall > now {
		return false, nil
	}
	i.LastCall, i.Busy = now, busy
	s.save(id, i)
	return true, nil
}

func (s *queueStore) retire(_ context.Context, id string, lastCall int64) (bool, error) {
	if s.instances[id].LastCall != lastCall {
		return false, nil
	}
	s.retired = append(s.retired, id)
	return true, nil
}

func (s *queueStore) save(id string, i instance) {
	if s.instances == nil {
		s.instances = map[string]instance{}
	}
	s.instances[id] = i
}

func (s *queueStore) find(_ context.Context, id string) (job, bool, error) {
	i := slices.IndexFunc(s.pending, func(j job) bool { return j.ID == id })
	if i < 0 {
		return job{}, false, nil
	}
	return s.pending[i], true, nil
}

func (s *queueStore) postpone(_ context.Context, changed job) error {
	for i, j := range s.pending {
		if j.ID == changed.ID {
			changed.NextAttempt = changed.RetryAt
			s.pending[i] = changed
		}
	}
	return nil
}

func ago(d time.Duration) int64 { return time.Now().Add(-d).Unix() }

func TestScalerReplacesOnlyASilentInstance(t *testing.T) {
	for _, test := range []struct {
		name     string
		known    *instance
		replaced bool
	}{
		{"first seen now", nil, false},
		{"still starting", &instance{FirstSeen: ago(startupLimit - time.Minute)}, false},
		{"never called", &instance{FirstSeen: ago(startupLimit)}, true},
		{"idle", &instance{FirstSeen: ago(time.Hour), LastCall: ago(silenceLimit - time.Minute)}, false},
		{"idle and silent", &instance{FirstSeen: ago(time.Hour), LastCall: ago(silenceLimit)}, true},
		{"long job", &instance{FirstSeen: ago(100 * time.Hour), LastCall: ago(99 * time.Hour), Busy: true}, false},
		{"item created again by a call", &instance{FirstSeen: ago(0), LastCall: ago(time.Hour), Busy: true}, false},
	} {
		a, store, group, _ := ec2TestApp(t, nil)
		if test.known != nil {
			store.save(testInstance, *test.known)
		}
		scheduled(t, a)
		if replaced := slices.Equal(group.terminated, []string{testInstance}); replaced != test.replaced {
			t.Errorf("%s: terminated %v", test.name, group.terminated)
		}
		if store.instances[testInstance].FirstSeen == 0 {
			t.Errorf("%s: the scaler did not remember the instance", test.name)
		}
	}
}

func TestWorkerRecordsWhetherTheInstanceIsBusy(t *testing.T) {
	a, store, group, _ := ec2TestApp(t, map[int64]string{1: "queued"})
	ctx := context.Background()
	next := ec2Request{Action: ec2Next, InstanceID: testInstance}
	call := func(busy bool) {
		t.Helper()
		if _, err := a.handleEC2Worker(ctx, next); err != nil {
			t.Fatal(err)
		}
		if i := store.instances[testInstance]; i.Busy != busy || i.LastCall < ago(time.Minute) {
			t.Fatalf("recorded %+v, want busy=%v", i, busy)
		}
	}
	call(false)
	store.pending = []job{a.testJob(t, 1, "lcp-ubuntu-latest")}
	call(true)
	store.pending = nil
	call(false)

	// During an outage the instance is not silent, but it is not busy either.
	store.instances = nil
	store.pending = []job{a.testJob(t, 2, "lcp-ubuntu-latest")}
	if _, err := a.handleEC2Worker(ctx, next); err == nil || store.instances[testInstance].LastCall == 0 {
		t.Fatalf("recorded %+v err=%v", store.instances, err)
	}

	// A call between the read of the scaler and its decision keeps the instance.
	if retired, err := store.retire(ctx, testInstance, 0); err != nil || retired {
		t.Fatalf("retired an instance that has just called: err=%v", err)
	}
	// Once the scaler has decided, the instance must not receive a job.
	store.pending = []job{a.testJob(t, 1, "lcp-ubuntu-latest")}
	store.retired = []string{testInstance}
	if got, err := a.handleEC2Worker(ctx, next); err == nil || got != (ec2Response{}) || len(group.terminated) != 0 {
		t.Fatalf("a retired instance got %+v err=%v", got, err)
	}
}

func queueOneJob(github *githubStub) {
	github.replies[repositories] = `{"repositories":[{"id":1,"full_name":"lcp/app"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[activeRuns] = `{"workflow_runs":[]}`
	github.replies[runJobs] = `{"jobs":[{"id":1,"run_id":7,"run_attempt":1,"status":"queued","labels":["lcp-ubuntu-latest"]}]}`
}

func TestPullFollowsTheCheckOfTheInstances(t *testing.T) {
	a, store, group, github := ec2TestApp(t, nil)
	queueOneJob(github)
	group.failure = errors.New("AWS is unavailable")
	scheduled(t, a)
	if len(store.created) != 1 {
		t.Fatalf("a failed check stopped the pull: queued %v", store.created)
	}

	// The same event terminates the silent instance and starts the next one. The
	// other instance runs a long job.
	const busy = "i-0fedcba9876543210"
	github.replies[runJobs] = `{"jobs":[
		{"id":1,"run_id":7,"run_attempt":1,"status":"queued","labels":["lcp-ubuntu-latest"]},
		{"id":2,"run_id":7,"run_attempt":1,"status":"in_progress","runner_name":"ec2-` + busy + `-0123456789ab"}]}`
	group.failure, group.others, group.desired = nil, []types.Instance{inService(busy)}, 2
	store.save(testInstance, instance{FirstSeen: ago(startupLimit)})
	store.save(busy, instance{FirstSeen: ago(time.Hour), LastCall: ago(time.Hour), Busy: true})
	scheduled(t, a)
	if !slices.Equal(group.terminated, []string{testInstance}) || !slices.Equal(group.resized, []int32{2}) {
		t.Fatalf("terminated %v, resized to %v", group.terminated, group.resized)
	}
}

func TestFailedLaunchBacksOff(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{1: "queued"})
	ctx := context.Background()
	queueOneJob(github)
	request := a.testJob(t, 1, "lcp-ubuntu-latest")
	store.pending = []job{request}
	failed := ec2Request{Action: ec2Failed, InstanceID: testInstance, RequestID: request.ID}
	for i, minutes := range []int64{1, 2, 4, 8, 16, 32, 60, 60} {
		before := time.Now().Unix()
		if got, err := a.handleEC2Worker(ctx, failed); err != nil || got != (ec2Response{}) {
			t.Fatalf("report answered %+v err=%v", got, err)
		}
		if delay := store.pending[0].NextAttempt - before; delay < minutes*60 || delay > minutes*60+5 {
			t.Fatalf("failure %d waits %d s, want %d min", i+1, delay, minutes)
		}
	}
	if store.instances[testInstance].Busy {
		t.Fatal("an instance that reports a failure is not busy")
	}

	// Nothing else can run, so the group stays asleep and the instance drains.
	scheduled(t, a)
	if len(group.resized) != 0 || len(store.created) != 0 {
		t.Fatalf("resized to %v for a request that backs off", group.resized)
	}
	got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Drain, InstanceID: testInstance})
	if err != nil || !got.Draining {
		t.Fatalf("a request that backs off kept the instance: %+v err=%v", got, err)
	}

	// Once the wait is over, the job needs an instance again, also while its
	// request is reserved for the one that starts its runner.
	store.pending[0].RetryAt, store.pending[0].NextAttempt = ago(0), ago(0)
	needsInstance := func() {
		t.Helper()
		group.desired = 0
		scheduled(t, a)
		if group.desired != 1 {
			t.Fatalf("no instance for %+v", store.pending[0])
		}
	}
	needsInstance()
	if got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance}); err != nil || got.RequestID != request.ID {
		t.Fatalf("got %+v err=%v", got, err)
	}
	needsInstance()

	// A late report about a dropped request, or one without ID, changes nothing.
	store.pending = nil
	if _, err := a.handleEC2Worker(ctx, failed); err != nil || len(store.pending) != 0 {
		t.Fatalf("late report: pending=%v err=%v", store.pending, err)
	}
	if _, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Failed, InstanceID: testInstance}); err == nil {
		t.Fatal("a report without request must be refused")
	}
}

func TestRefusedJITConfigurationDoesNotBlockOtherJobs(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{1: "queued", 2: "queued"})
	ctx := context.Background()
	drain := ec2Request{Action: ec2Drain, InstanceID: testInstance}
	refused := a.testJob(t, 1, "lcp-ubuntu-latest")
	refused.Repository = "lcp/refused"
	reset := func() { store.pending = []job{refused, a.testJob(t, 2, "lcp-ubuntu-24.04")} }

	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity} {
		reset()
		github.refused = map[string]int{"lcp/refused": status}
		got, err := a.handleEC2Worker(ctx, drain)
		if err != nil || got.RequestID != "lcp-ubuntu-24.04" || store.pending[0].Failures != 1 || store.pending[1].Failures != 0 {
			t.Fatalf("HTTP %d: got %+v err=%v pending=%+v", status, got, err, store.pending)
		}
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadGateway} {
		reset()
		github.refused = map[string]int{"lcp/refused": status}
		if _, err := a.handleEC2Worker(ctx, drain); err == nil || store.pending[0].Failures != 0 || len(group.terminated) != 0 {
			t.Fatalf("HTTP %d must keep the instance: err=%v pending=%+v", status, err, store.pending)
		}
	}

	// With nothing else to run, the instance drains.
	reset()
	store.pending = store.pending[:1]
	github.refused = map[string]int{"lcp/refused": http.StatusForbidden}
	if got, err := a.handleEC2Worker(ctx, drain); err != nil || !got.Draining {
		t.Fatalf("got %+v err=%v", got, err)
	}
}

func TestRateLimitIsNotARefusal(t *testing.T) {
	forbidden := &githubError{Status: http.StatusForbidden}
	limited := &githubError{Status: http.StatusForbidden, RateLimited: true}
	if !refusedByGitHub(forbidden) || refusedByGitHub(limited) {
		t.Fatal("only a 403 without a rate limit is a refusal")
	}
}
