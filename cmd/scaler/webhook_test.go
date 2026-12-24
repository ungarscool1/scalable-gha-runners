package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

type testSecret struct{}

func (testSecret) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return &secretsmanager.GetSecretValueOutput{SecretString: aws.String(`{"webhook_secret":"test-key"}`)}, nil
}

type recordJobs struct {
	jobStore
	saved map[string]job
}

func (s recordJobs) claimSweep(context.Context, string, int64, int64) (bool, error) {
	return true, nil
}

func (s recordJobs) create(_ context.Context, j job) (bool, error) {
	_, found := s.saved[j.ID]
	s.saved[j.ID] = j
	return !found, nil
}

func TestWorkflowWebhook(t *testing.T) {
	store, group := recordJobs{saved: make(map[string]job)}, &scalingStub{}
	a := app{jobs: store, secrets: testSecret{}, ec2: ec2Pool{client: group}, configuration: configuration{
		Routes: map[string]route{
			"project": {Repositories: map[string]int64{"owner/repo": 42, "owner/another": 43}, InstallationID: 10, Profiles: []string{"lcp-ubuntu"}},
		},
		Profiles: map[string]profile{"lcp-ubuntu": {Labels: []string{"self-hosted", "lcp-ubuntu"}}},
	}}
	var wf workflowEvent
	wf.Action, wf.Job.ID, wf.Job.Attempt = "queued", 21, 1
	wf.Repository.ID, wf.Repository.FullName, wf.Installation.ID = 42, "owner/repo", 10
	send := func(authenticated bool) int {
		t.Helper()
		raw, err := json.Marshal(wf)
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte("test-key"))
		mac.Write(raw)
		if !authenticated {
			mac.Write([]byte("tampered"))
		}
		return a.webhook(context.Background(), "project", events.LambdaFunctionURLRequest{
			Body: string(raw),
			Headers: map[string]string{
				"x-github-event":      "workflow_job",
				"x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
			},
		}).StatusCode
	}

	wf.Job.Labels = []string{"ubuntu-latest"}
	if got := send(false); got != 401 {
		t.Fatalf("invalid signature returned %d", got)
	}
	if got := send(true); got != 204 {
		t.Fatalf("non-profile label returned %d", got)
	}
	wf.Job.Labels = []string{"self-hosted", "LCP-Ubuntu"}
	wf.Repository.ID++
	if got := send(true); got != 204 {
		t.Fatalf("unassigned repo returned %d", got)
	}
	wf.Repository.ID--
	wf.Installation.ID++
	if got := send(true); got != 204 {
		t.Fatalf("another installation returned %d", got)
	}
	wf.Installation.ID--
	for range 2 {
		if got := send(true); got != 202 {
			t.Fatalf("queued event returned %d", got)
		}
	}
	if len(store.saved) != 1 || group.woken != 1 {
		t.Fatalf("duplicate webhook produced %d requests and %d wake-ups", len(store.saved), group.woken)
	}
	wf.Job.Attempt++
	if got := send(true); got != 202 || len(store.saved) != 2 {
		t.Fatalf("rerun returned %d with %d requests", got, len(store.saved))
	}
}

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

func TestSelectRedeliveries(t *testing.T) {
	now := time.Now()
	at := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	list := []delivery{
		{ID: 1, GUID: "a", Event: "workflow_job", Action: "queued", StatusCode: 429, DeliveredAt: at(1), InstallationID: 7},
		{ID: 2, GUID: "b", Event: "workflow_job", Action: "queued", StatusCode: 429, DeliveredAt: at(2), InstallationID: 7},
		{ID: 3, GUID: "b", Event: "workflow_job", Action: "queued", StatusCode: 202, DeliveredAt: at(1), InstallationID: 7}, // redelivered fine
		{ID: 4, GUID: "c", Event: "workflow_job", Action: "completed", StatusCode: 429, DeliveredAt: at(3), InstallationID: 7},
		{ID: 5, GUID: "d", Event: "workflow_job", Action: "queued", StatusCode: 401, DeliveredAt: at(3), InstallationID: 7},
		{ID: 6, GUID: "e", Event: "workflow_job", Action: "queued", StatusCode: 503, DeliveredAt: at(4), InstallationID: 7},
		{ID: 7, GUID: "f", Event: "workflow_job", Action: "queued", StatusCode: 429, DeliveredAt: at(5), InstallationID: 8},
		{ID: 8, GUID: "g", Event: "workflow_job", Action: "queued", StatusCode: 429, DeliveredAt: now.Add(-launchWindow - time.Minute), InstallationID: 7},
		{ID: 9, GUID: "e", Event: "workflow_job", Action: "queued", StatusCode: 503, DeliveredAt: at(9), InstallationID: 7}, // older attempt of e
	}
	got := selectRedeliveries(list, 7, now, 10)
	want := []int64{1, 6}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("selected %v, want %v", got, want)
	}
	if got := selectRedeliveries(list, 7, now, 1); len(got) != 1 {
		t.Fatalf("limit ignored: %v", got)
	}
}
