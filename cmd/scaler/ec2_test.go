package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

const testInstance = "i-0123456789abcdef0"

type queueStore struct {
	jobStore
	pending   []job
	created   []job
	finished  []string
	reclaimed string
}

func (s *queueStore) due(_ context.Context, phase string, _ int64) ([]job, error) {
	if phase != pendingLaunch {
		return nil, nil
	}
	return s.pending, nil
}
func (s *queueStore) lease(context.Context, job, int64) (bool, error) { return true, nil }
func (s *queueStore) claimSweep(context.Context, string, int64, int64) (bool, error) {
	return true, nil
}

func (s *queueStore) finish(_ context.Context, id, _ string) error {
	s.finished = append(s.finished, id)
	return nil
}

type scalingStub struct {
	woken      int
	terminated []string
}

func (s *scalingStub) DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	return &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []types.AutoScalingGroup{{
		Instances: []types.Instance{{InstanceId: aws.String(testInstance), LifecycleState: types.LifecycleStateInService}},
	}}}, nil
}

func (s *scalingStub) SetDesiredCapacity(context.Context, *autoscaling.SetDesiredCapacityInput, ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error) {
	s.woken++
	return &autoscaling.SetDesiredCapacityOutput{}, nil
}

func (s *scalingStub) TerminateInstanceInAutoScalingGroup(_ context.Context, input *autoscaling.TerminateInstanceInAutoScalingGroupInput, _ ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	s.terminated = append(s.terminated, aws.ToString(input.InstanceId))
	return &autoscaling.TerminateInstanceInAutoScalingGroupOutput{}, nil
}

type appSecret struct{ value string }

func (s appSecret) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return &secretsmanager.GetSecretValueOutput{SecretString: &s.value}, nil
}

type githubStub struct {
	labels []string
	run    string
	reruns int
}

func (s *githubStub) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := http.StatusCreated, `{"token":"installation-token"}`
	if strings.HasSuffix(req.URL.Path, "/actions/runs/7") {
		status, body = http.StatusOK, s.run
	}
	if strings.HasSuffix(req.URL.Path, "/actions/jobs/1/rerun") {
		s.reruns++
	}
	if strings.HasSuffix(req.URL.Path, "/generate-jitconfig") {
		var input struct{ Labels []string }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			return nil, err
		}
		s.labels = input.Labels
		body = `{"encoded_jit_config":"jit"}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func ec2TestApp(t *testing.T, status map[int64]string) (*app, *queueStore, *scalingStub, *githubStub) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := json.Marshal(credentials{
		WebhookSecret: "test-key",
		AppID:         1,
		PrivateKey:    string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	store, group, github := &queueStore{}, &scalingStub{}, &githubStub{}
	return &app{
		configuration: configuration{
			Routes: map[string]route{"lcp": {Owners: []string{"lcp"}, Profiles: []string{"lcp-ubuntu-latest", "lcp-ubuntu-24.04"}}},
			Profiles: map[string]profile{
				"lcp-ubuntu-latest": {Image: "registry/runner:ubuntu-latest", Labels: []string{"self-hosted", "lcp-ubuntu-latest"}},
				"lcp-ubuntu-24.04":  {Image: "registry/runner:ubuntu-24.04", Labels: []string{"self-hosted", "lcp-ubuntu-24.04"}},
			},
		},
		jobs:    store,
		ec2:     ec2Pool{group: "runners", client: group},
		secrets: appSecret{string(secret)},
		http:    &http.Client{Transport: github},
		jobStatus: func(_ context.Context, _ route, j job) (string, error) {
			if s, ok := status[j.JobID]; ok {
				return s, nil
			}
			return "", errors.New("GitHub is unavailable")
		},
	}, store, group, github
}

func (a *app) testJob(t *testing.T, id int64, label string) job {
	t.Helper()
	p, ok := a.matchProfile(a.Routes["lcp"], []string{label})
	if !ok {
		t.Fatalf("no profile serves %s", label)
	}
	return job{ID: label, JobID: id, Route: "lcp", Repository: "lcp/app", RepoID: 1, Profile: p, Pending: pendingLaunch, LaunchBy: time.Now().Add(time.Hour).Unix()}
}

func TestEC2WorkerRunsTheImageOfTheLabel(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{1: "completed", 2: "queued"})
	store.pending = []job{a.testJob(t, 1, "lcp-ubuntu-latest"), a.testJob(t, 2, "lcp-ubuntu-24.04")}

	got, err := a.handleEC2Worker(context.Background(), ec2Request{Action: ec2Drain, InstanceID: testInstance})
	if err != nil {
		t.Fatal(err)
	}
	if got != (ec2Response{Image: "registry/runner:ubuntu-24.04", JITConfig: "jit"}) {
		t.Fatalf("unexpected response %+v", got)
	}
	if !slices.Equal(github.labels, []string{"self-hosted", "lcp-ubuntu-24.04"}) {
		t.Fatalf("runner registered with labels %v", github.labels)
	}
	// The served job stays pending until GitHub reports that it started.
	if !slices.Equal(store.finished, []string{"lcp-ubuntu-latest"}) || len(group.terminated) != 0 {
		t.Fatalf("finished %v, terminated %v", store.finished, group.terminated)
	}
}

func TestEC2WorkerDrainsOnlyAnEmptyQueue(t *testing.T) {
	a, store, group, _ := ec2TestApp(t, nil)
	ctx := context.Background()
	drain := ec2Request{Action: ec2Drain, InstanceID: testInstance}

	store.pending = []job{a.testJob(t, 1, "lcp-ubuntu-latest")}
	if _, err := a.handleEC2Worker(ctx, drain); err == nil || len(group.terminated) != 0 {
		t.Fatalf("a GitHub outage must keep the instance: err=%v terminated=%v", err, group.terminated)
	}

	store.pending = nil
	if got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance}); err != nil || got != (ec2Response{}) || len(group.terminated) != 0 {
		t.Fatalf("next must never terminate: %+v err=%v", got, err)
	}
	if _, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Drain, InstanceID: "i-0fedcba9876543210"}); err == nil || len(group.terminated) != 0 {
		t.Fatal("an instance outside the group must be refused")
	}
	if got, err := a.handleEC2Worker(ctx, drain); err != nil || !got.Draining || !slices.Equal(group.terminated, []string{testInstance}) {
		t.Fatalf("empty queue did not drain: %+v err=%v", got, err)
	}
}

func TestRetryWakesTheGroupWhileJobsWait(t *testing.T) {
	a, store, group, _ := ec2TestApp(t, nil)
	a.Routes = nil // no GitHub calls
	ctx := context.Background()
	if err := a.retryWork(ctx); err != nil || group.woken != 0 {
		t.Fatalf("an empty queue woke the group: err=%v woken=%d", err, group.woken)
	}
	expired := job{ID: "expired", Pending: pendingLaunch, LaunchBy: time.Now().Unix()}
	store.pending = []job{expired}
	if err := a.retryWork(ctx); err != nil || group.woken != 0 || len(store.finished) != 1 {
		t.Fatalf("an expired request must be dropped: err=%v woken=%d finished=%v", err, group.woken, store.finished)
	}
	store.pending = []job{expired, {ID: "waiting", Pending: pendingLaunch, LaunchBy: time.Now().Add(time.Hour).Unix()}}
	if err := a.retryWork(ctx); err != nil || group.woken != 1 {
		t.Fatalf("a waiting job did not wake the group: err=%v woken=%d", err, group.woken)
	}
}

func (s *queueStore) interrupted(_ context.Context, id string) (bool, error) {
	return s.reclaimed == id, nil
}

func (s *queueStore) recordInterruption(_ context.Context, id string, _ int64) error {
	s.reclaimed = id
	return nil
}

func (s *queueStore) create(_ context.Context, j job) (bool, error) {
	s.created = append(s.created, j)
	return true, nil
}

func TestSpotInterruptionRunsTheJobAgain(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{2: "queued"})
	ctx := context.Background()
	completed := func(conclusion string, attempt int64) workflowEvent {
		var w workflowEvent
		w.Repository.ID, w.Repository.FullName = 1, "lcp/app"
		w.Job.ID, w.Job.RunID, w.Job.Attempt = 1, 7, attempt
		w.Job.Conclusion, w.Job.RunnerName = conclusion, "ec2-"+testInstance+"-0123456789ab"
		return w
	}

	// A failure on a healthy instance is the job's own.
	if got := a.jobCompleted(ctx, "lcp", completed("failure", 1)); got.StatusCode != 204 || len(store.created) != 0 {
		t.Fatalf("ordinary failure planned a re-run: %d %v", got.StatusCode, store.created)
	}

	notice := `{"source":"aws.ec2","detail-type":"EC2 Spot Instance Interruption Warning","detail":{"instance-id":"` + testInstance + `"}}`
	if _, err := a.handle(ctx, json.RawMessage(notice)); err != nil || store.reclaimed != testInstance {
		t.Fatalf("notice not recorded: %v %q", err, store.reclaimed)
	}
	for _, w := range []workflowEvent{completed("success", 1), completed("failure", maxRerunAttempt)} {
		if a.jobCompleted(ctx, "lcp", w); len(store.created) != 0 {
			t.Fatalf("%s at attempt %d planned a re-run", w.Job.Conclusion, w.Job.Attempt)
		}
	}
	if got := a.jobCompleted(ctx, "lcp", completed("cancelled", 1)); got.StatusCode != 202 || len(store.created) != 1 {
		t.Fatalf("lost job not planned: %d %v", got.StatusCode, store.created)
	}
	j := store.created[0]

	github.run = `{"status":"in_progress","run_attempt":1}`
	if err := a.rerun(ctx, j); err != nil || github.reruns != 0 || len(store.finished) != 0 {
		t.Fatalf("re-run must wait for the workflow run: err=%v reruns=%d", err, github.reruns)
	}
	github.run = `{"status":"completed","run_attempt":2}`
	if err := a.rerun(ctx, j); err != nil || github.reruns != 0 || len(store.finished) != 1 {
		t.Fatalf("a run that already restarted must be left alone: err=%v reruns=%d", err, github.reruns)
	}
	github.run = `{"status":"completed","run_attempt":1}`
	if err := a.rerun(ctx, j); err != nil || github.reruns != 1 || len(store.finished) != 2 {
		t.Fatalf("job not run again: err=%v reruns=%d", err, github.reruns)
	}

	// The reclaimed instance leaves without taking the next job.
	store.pending = []job{a.testJob(t, 2, "lcp-ubuntu-latest")}
	got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance})
	if err != nil || got != (ec2Response{Draining: true}) || len(group.terminated) != 1 {
		t.Fatalf("reclaimed instance got %+v err=%v", got, err)
	}
}
