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
	dropped   []string
	reserved  []string
	finished  int
	reclaimed string
	instances map[string]instance
	retired   []string
}

func (s *queueStore) due(_ context.Context, phase string, now int64) ([]job, error) {
	var jobs []job
	for _, j := range s.pending {
		if phase == pendingLaunch && j.NextAttempt <= now {
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}
func (s *queueStore) lease(context.Context, job, int64) (bool, error) { return true, nil }
func (s *queueStore) waiting(context.Context) (map[int64]job, error) {
	known := map[int64]job{}
	for _, j := range s.pending {
		known[j.JobID] = j
	}
	return known, nil
}

func (s *queueStore) reserve(_ context.Context, id string, until int64) error {
	s.reserved = append(s.reserved, id)
	for i := range s.pending {
		if s.pending[i].ID == id {
			s.pending[i].NextAttempt = until
		}
	}
	return nil
}

func (s *queueStore) drop(_ context.Context, id string) error {
	s.dropped = append(s.dropped, id)
	return nil
}

func (s *queueStore) finishRerun(context.Context, string) error {
	s.finished++
	return nil
}

func inService(id string) types.Instance {
	return types.Instance{InstanceId: aws.String(id), LifecycleState: types.LifecycleStateInService}
}

type scalingStub struct {
	failure    error            // of DescribeAutoScalingGroups
	others     []types.Instance // besides testInstance
	desired    int32
	resized    []int32
	terminated []string
}

func (s *scalingStub) DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	if s.failure != nil {
		return nil, s.failure
	}
	return &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []types.AutoScalingGroup{{
		DesiredCapacity: aws.Int32(s.desired), MaxSize: aws.Int32(3),
		Instances: append([]types.Instance{inService(testInstance)}, s.others...),
	}}}, nil
}

func (s *scalingStub) SetDesiredCapacity(_ context.Context, input *autoscaling.SetDesiredCapacityInput, _ ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error) {
	s.desired = aws.ToInt32(input.DesiredCapacity)
	s.resized = append(s.resized, s.desired)
	return &autoscaling.SetDesiredCapacityOutput{}, nil
}

func (s *scalingStub) TerminateInstanceInAutoScalingGroup(_ context.Context, input *autoscaling.TerminateInstanceInAutoScalingGroupInput, _ ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error) {
	s.terminated = append(s.terminated, aws.ToString(input.InstanceId))
	if aws.ToBool(input.ShouldDecrementDesiredCapacity) {
		s.desired = max(s.desired-1, 0)
	}
	return &autoscaling.TerminateInstanceInAutoScalingGroupOutput{}, nil
}

type appSecret struct{ value string }

func (s appSecret) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return &secretsmanager.GetSecretValueOutput{SecretString: &s.value}, nil
}

// githubStub answers a GET with the body registered for its path and query,
// and with a 500 when there is none.
type githubStub struct {
	replies map[string]string
	refused map[string]int // the status of the JIT configurations of a repository
	labels  []string
	reruns  int
}

func (s *githubStub) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body := http.StatusCreated, `{"token":"installation-token"}`
	if req.Method == http.MethodGet {
		status = http.StatusOK
		var found bool
		if body, found = s.replies[req.URL.RequestURI()]; !found {
			status = http.StatusInternalServerError
		}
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
		repository := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/repos/"), "/actions/runners/generate-jitconfig")
		if refused, ok := s.refused[repository]; ok {
			status = refused
		}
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
		AppID:      1,
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	store, group, github := &queueStore{}, &scalingStub{}, &githubStub{replies: map[string]string{}}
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
	return job{ID: label, JobID: id, Route: "lcp", Repository: "lcp/app", RepoID: 1, Profile: p.Name, Pending: pendingLaunch}
}

func TestEC2WorkerRunsTheImageOfTheLabel(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{1: "completed", 2: "queued", 3: "queued"})
	removed := job{ID: "removed-label", JobID: 3, Route: "lcp", Profile: "removed-label"}
	store.pending = []job{removed, a.testJob(t, 1, "lcp-ubuntu-latest"), a.testJob(t, 2, "lcp-ubuntu-24.04")}

	got, err := a.handleEC2Worker(context.Background(), ec2Request{Action: ec2Drain, InstanceID: testInstance})
	if err != nil {
		t.Fatal(err)
	}
	if got != (ec2Response{Image: "registry/runner:ubuntu-24.04", JITConfig: "jit", RequestID: "lcp-ubuntu-24.04"}) {
		t.Fatalf("unexpected response %+v", got)
	}
	if !slices.Equal(github.labels, []string{"self-hosted", "lcp-ubuntu-24.04"}) {
		t.Fatalf("runner registered with labels %v", github.labels)
	}
	// The served job stays pending until GitHub reports that it started.
	if !slices.Equal(store.dropped, []string{"removed-label", "lcp-ubuntu-latest"}) || !slices.Equal(store.reserved, []string{"lcp-ubuntu-24.04"}) || len(group.terminated) != 0 {
		t.Fatalf("dropped %v, reserved %v, terminated %v", store.dropped, store.reserved, group.terminated)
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

func TestOneIdleInstanceStays(t *testing.T) {
	const lower, higher = "i-00000000000000000", "i-fffffffffffffffff"
	for _, test := range []struct {
		name   string
		other  string
		state  types.LifecycleState
		queued bool
		leaves bool
	}{
		{"another instance stays", lower, types.LifecycleStateInService, false, true},
		{"the other one leaves", higher, types.LifecycleStateInService, false, false},
		{"the other one is stopping", lower, types.LifecycleStateTerminating, false, false},
		{"a job is waiting", lower, types.LifecycleStateInService, true, false},
	} {
		a, store, group, _ := ec2TestApp(t, map[int64]string{1: "queued"})
		group.others = []types.Instance{{InstanceId: aws.String(test.other), LifecycleState: test.state}}
		if test.queued {
			store.pending = []job{a.testJob(t, 1, "lcp-ubuntu-latest")}
		}
		got, err := a.handleEC2Worker(context.Background(), ec2Request{Action: ec2Spare, InstanceID: testInstance})
		if err != nil {
			t.Fatal(err)
		}
		if got.Draining != test.leaves || (len(group.terminated) == 1) != test.leaves || (got.Image != "") != test.queued {
			t.Errorf("%s: %+v, terminated %v", test.name, got, group.terminated)
		}
	}
}

func TestGroupGrowsWithTheJobs(t *testing.T) {
	for _, test := range []struct {
		name          string
		jobs          int
		desired, want int32
	}{
		{"one job starts one instance", 1, 0, 1},
		{"one instance per job", 2, 1, 2},
		{"never above the maximum", 273, 1, 3},
		{"enough instances", 2, 2, 2},
		{"never lowered while instances may be busy", 1, 3, 3},
	} {
		group := &scalingStub{desired: test.desired}
		if err := (ec2Pool{group: "runners", client: group}).grow(context.Background(), test.jobs); err != nil {
			t.Fatal(err)
		}
		if group.desired != test.want || (test.want == test.desired && len(group.resized) != 0) {
			t.Errorf("%s: capacity %d after %v, want %d", test.name, group.desired, group.resized, test.want)
		}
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
