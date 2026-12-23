package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"

	"github.com/ungarscool1/scalable-gha-runners/internal/runnerapi"
)

type lifecycleStore struct {
	jobStore
	saved job
}

func (s *lifecycleStore) get(_ context.Context, id string) (job, error) {
	if s.saved.ID == id {
		return s.saved, nil
	}
	return job{}, nil
}

func (s *lifecycleStore) lease(_ context.Context, j job, _ int64) (bool, error) {
	return s.saved.Pending == j.Pending, nil
}

func (s *lifecycleStore) recordVM(_ context.Context, id, microVMID string) error {
	s.saved.MicroVMID = microVMID
	s.saved.Pending = ""
	return nil
}

func (s *lifecycleStore) queueStop(_ context.Context, _ string, _ int64) (bool, error) {
	s.saved.Pending = pendingStop
	return true, nil
}

func (s *lifecycleStore) releaseSlot(context.Context, string) error { return nil }

func (s *lifecycleStore) finish(_ context.Context, _ string, phase string) error {
	s.saved.Terminated = phase == pendingStop
	s.saved.Pending = ""
	return nil
}

type microvmStub struct {
	runs  []*lambdamicrovms.RunMicrovmInput
	stops []string
}

func (s *microvmStub) RunMicrovm(_ context.Context, input *lambdamicrovms.RunMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.RunMicrovmOutput, error) {
	s.runs = append(s.runs, input)
	if len(s.runs) == 1 {
		return nil, errors.New("response lost")
	}
	return &lambdamicrovms.RunMicrovmOutput{MicrovmId: aws.String("mvm-example")}, nil
}

func (s *microvmStub) TerminateMicrovm(_ context.Context, input *lambdamicrovms.TerminateMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.TerminateMicrovmOutput, error) {
	s.stops = append(s.stops, aws.ToString(input.MicrovmIdentifier))
	return &lambdamicrovms.TerminateMicrovmOutput{}, nil
}

func TestMicrovmLifecycle(t *testing.T) {
	ctx := context.Background()
	j := job{
		ID:          strings.Repeat("a", 64),
		Ticket:      strings.Repeat("b", 64),
		ClientToken: strings.Repeat("c", 64),
		Pending:     pendingLaunch,
		LaunchBy:    time.Now().Add(time.Minute).Unix(),
		CallbackURL: "https://abc.lambda-url.eu-west-1.on.aws",
		Profile: profile{
			ImageARN:       "microvm-image:example",
			ImageVersion:   "1.2",
			MaximumSeconds: 100,
		},
	}
	store := &lifecycleStore{saved: j}
	backend := &microvmStub{}
	scaler := &app{jobs: store, microvms: backend}

	if err := scaler.launch(ctx, j); err == nil {
		t.Fatal("expected an ambiguous launch failure")
	}
	if err := scaler.launch(ctx, j); err != nil {
		t.Fatal(err)
	}
	for _, request := range backend.runs {
		if aws.ToString(request.ClientToken) != j.ClientToken || aws.ToString(request.ImageVersion) != "1.2" {
			t.Fatal("launch retry changed the client token or image version")
		}
		var payload runnerapi.Start
		if err := json.Unmarshal([]byte(aws.ToString(request.RunHookPayload)), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Job != j.ID || payload.Value != j.Ticket || payload.CallbackURL != j.CallbackURL {
			t.Fatal("launch did not pass the expected bootstrap fields")
		}
	}

	complete := func(ticket string) int {
		t.Helper()
		body, err := json.Marshal(runnerapi.Completion{
			Ticket: runnerapi.Ticket{Job: j.ID, Value: ticket},
			Result: "finished",
		})
		if err != nil {
			t.Fatal(err)
		}
		return scaler.complete(ctx, events.LambdaFunctionURLRequest{Body: string(body)}).StatusCode
	}
	if status := complete(strings.Repeat("d", 64)); status != 403 {
		t.Fatalf("invalid completion ticket returned %d", status)
	}
	for range 2 {
		if status := complete(j.Ticket); status != 202 {
			t.Fatalf("completion returned %d", status)
		}
	}
	if len(backend.stops) != 1 || backend.stops[0] != "mvm-example" || !store.saved.Terminated {
		t.Fatalf("expected one termination of the stored VM, got %v", backend.stops)
	}
}

type slotStore struct {
	jobStore
	allow    bool
	acquired int
	released []string
}

func (s *slotStore) lease(context.Context, job, int64) (bool, error) { return true, nil }

func (s *slotStore) acquireSlot(context.Context, job, int64) (bool, error) {
	s.acquired++
	return s.allow, nil
}

func (s *slotStore) releaseSlot(_ context.Context, id string) error {
	s.released = append(s.released, id)
	return nil
}

func (s *slotStore) recordVM(context.Context, string, string) error { return nil }

func TestLaunchHonorsProfileLimit(t *testing.T) {
	j := job{
		ID:          strings.Repeat("a", 64),
		Ticket:      strings.Repeat("b", 64),
		ClientToken: strings.Repeat("c", 64),
		Pending:     pendingLaunch,
		LaunchBy:    time.Now().Add(time.Minute).Unix(),
		Profile:     profile{Name: "p", MaxConcurrent: 2},
	}
	store := &slotStore{}
	backend := &microvmStub{runs: make([]*lambdamicrovms.RunMicrovmInput, 1)} // skip the simulated failure
	scaler := &app{jobs: store, microvms: backend}

	if err := scaler.launch(context.Background(), j); err != nil || len(backend.runs) != 1 {
		t.Fatalf("job at capacity started a VM: err=%v runs=%d", err, len(backend.runs)-1)
	}
	store.allow = true
	if err := scaler.launch(context.Background(), j); err != nil || len(backend.runs) != 2 {
		t.Fatalf("job below capacity did not start: err=%v runs=%d", err, len(backend.runs)-1)
	}

	j.Profile.MaxConcurrent = 0
	before := store.acquired
	if err := scaler.launch(context.Background(), j); err != nil || store.acquired != before {
		t.Fatal("an unlimited profile must not touch the slot counter")
	}
}

func TestLaunchSkipsOnlyCancelledJobs(t *testing.T) {
	j := job{
		ID:          strings.Repeat("a", 64),
		Ticket:      strings.Repeat("b", 64),
		ClientToken: strings.Repeat("c", 64),
		Route:       "r",
		Repository:  "o/r",
		JobID:       42,
		Pending:     pendingLaunch,
		LaunchBy:    time.Now().Add(time.Minute).Unix(),
	}
	for _, test := range []struct {
		status string
		runs   int
	}{{"queued", 1}, {"in_progress", 1}, {"completed", 1}, {"cancelled", 0}, {"gone", 0}} {
		store := &lifecycleStore{saved: j}
		backend := &microvmStub{runs: make([]*lambdamicrovms.RunMicrovmInput, 1)} // skip the simulated failure
		scaler := &app{
			jobs: store, microvms: backend,
			configuration: configuration{Routes: map[string]route{"r": {Provider: "github"}}},
			jobStatus:     func(context.Context, route, job) (string, error) { return test.status, nil },
		}
		if err := scaler.launch(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		if got := len(backend.runs) - 1; got != test.runs {
			t.Errorf("status %q started %d VMs, want %d", test.status, got, test.runs)
		}
	}
}

func (s *lifecycleStore) runnerCapacity(context.Context, string, int64) (int, error) { return 0, nil }
func (s *lifecycleStore) rememberCallback(context.Context, string) error             { return nil }
func (s *lifecycleStore) callback(context.Context) (string, error)                   { return "", nil }
func (s *slotStore) runnerCapacity(context.Context, string, int64) (int, error)      { return 0, nil }
func (s *slotStore) rememberCallback(context.Context, string) error                  { return nil }
func (s *slotStore) callback(context.Context) (string, error)                        { return "", nil }
