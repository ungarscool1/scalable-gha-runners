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

func (s recordJobs) create(_ context.Context, j job) (bool, error) {
	s.saved[j.ID] = j
	// Skip RunMicrovm here so the test exercises only webhook routing.
	return false, nil
}

func TestWorkflowWebhook(t *testing.T) {
	for _, test := range []struct {
		provider string
		labels   []string
		event    string
		sig      string
		prefix   string
	}{
		{"github", []string{"self-hosted", "MICROVM-DOCKER"}, "x-github-event", "x-hub-signature-256", "sha256="},
		{"gitea", []string{"microvm-docker"}, "x-gitea-event", "x-gitea-signature", ""},
	} {
		t.Run(test.provider, func(t *testing.T) {
			store := recordJobs{saved: make(map[string]job)}
			a := app{jobs: store, secrets: testSecret{}, configuration: configuration{
				Routes: map[string]route{
					"project": {Provider: test.provider, Repositories: map[string]int64{"owner/repo": 42, "owner/another": 43}, InstallationID: 10, Profiles: []string{"microvm-docker"}},
				},
				Profiles: map[string]profile{
					"microvm-docker": {Provider: test.provider, Labels: []string{"self-hosted", "microvm-docker"}},
				},
			}}
			var wf workflowEvent
			wf.Action, wf.Job.ID, wf.Job.Attempt, wf.Job.Labels = "queued", 21, 1, test.labels
			wf.Repository.ID, wf.Repository.FullName, wf.Installation.ID = 42, "owner/repo", 10
			req := events.LambdaFunctionURLRequest{
				Headers: map[string]string{test.event: "workflow_job"},
				RequestContext: events.LambdaFunctionURLRequestContext{
					DomainName: "123abc.lambda-url.eu-west-3.on.aws",
				},
			}
			send := func(authenticated bool) int {
				t.Helper()
				raw, err := json.Marshal(wf)
				if err != nil {
					t.Fatal(err)
				}
				req.Body = string(raw)
				mac := hmac.New(sha256.New, []byte("test-key"))
				mac.Write(raw)
				if !authenticated {
					mac.Write([]byte("tampered"))
				}
				req.Headers[test.sig] = test.prefix + hex.EncodeToString(mac.Sum(nil))
				return a.webhook(context.Background(), "project", req).StatusCode
			}
			if got := send(false); got != 401 {
				t.Fatalf("invalid signature returned %d", got)
			}
			wf.Job.Labels = []string{"ubuntu-latest"}
			if got := send(true); got != 204 {
				t.Fatalf("non-profile label returned %d", got)
			}
			wf.Job.Labels = test.labels
			wf.Repository.ID++
			if got := send(true); got != 204 {
				t.Fatalf("unassigned repo returned %d", got)
			}
			wf.Repository.ID--
			for range 2 {
				if got := send(true); got != 202 {
					t.Fatalf("queued event returned %d", got)
				}
			}
			if len(store.saved) != 1 {
				t.Fatalf("duplicate webhook produced %d launch keys", len(store.saved))
			}
			wf.Job.Attempt++
			if got := send(true); got != 202 || len(store.saved) != 2 {
				t.Fatalf("rerun returned %d with %d launch keys", got, len(store.saved))
			}
			for _, j := range store.saved {
				if j.CallbackURL != "https://123abc.lambda-url.eu-west-3.on.aws" {
					t.Fatalf("unexpected bootstrap URL: %q", j.CallbackURL)
				}
			}
		})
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
		"microvm": {Provider: "github", Labels: []string{"linux", "microvm", "self-hosted"}},
	}}}
	r := route{Provider: "github", Profiles: []string{"microvm"}}
	if _, ok := a.matchProfile(r, []string{"self-hosted"}); ok {
		t.Fatal("a bare self-hosted label matched without default_profile")
	}
	r.DefaultProfile = "microvm"
	for _, test := range []struct {
		labels []string
		want   bool
	}{
		{[]string{"self-hosted"}, true},
		{[]string{"Self-Hosted", "linux"}, true},
		{[]string{"self-hosted", "gpu"}, false},
		{[]string{"ubuntu-24.04"}, false},
		{[]string{"self-hosted", "microvm"}, true},
	} {
		p, ok := a.matchProfile(r, test.labels)
		if ok != test.want || (ok && p.Name != "microvm") {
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
