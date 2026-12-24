package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// A job may wait this long for capacity. AWS quotas and the per-profile limit
// can keep it queued for hours when many jobs arrive together. A VM started
// for a job GitHub already served exits after its idle timeout.
const launchWindow = 6 * time.Hour

var (
	functionDomain = regexp.MustCompile(`^[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.on\.aws$`)
	code           = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type workflowEvent struct {
	Action       string `json:"action"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
	Job struct {
		ID      int64    `json:"id"`
		Attempt int64    `json:"run_attempt"`
		Labels  []string `json:"labels"`

		RunID      int64  `json:"run_id"`
		RunnerName string `json:"runner_name"`
		Conclusion string `json:"conclusion"`
	} `json:"workflow_job"`
}

func (a *app) webhook(ctx context.Context, name string, req events.LambdaFunctionURLRequest) events.LambdaFunctionURLResponse {
	r, found := a.Routes[name]
	if !found {
		return response(404)
	}
	body, valid := requestBody(req, 2<<20)
	if !valid {
		return response(400)
	}
	event, signature := req.Headers["x-github-event"], req.Headers["x-hub-signature-256"]
	if r.Provider == "gitea" {
		event, signature = req.Headers["x-gitea-event"], req.Headers["x-gitea-signature"]
	} else if !strings.HasPrefix(signature, "sha256=") {
		return response(401)
	} else {
		signature = strings.TrimPrefix(signature, "sha256=")
	}
	if !code.MatchString(signature) {
		return response(401)
	}

	secret, err := a.readSecret(ctx, r.SecretARN)
	if err != nil {
		return failed("webhook secret", err)
	}
	if !validSignature(body, secret.WebhookSecret, signature) {
		return response(401)
	}
	if event != "workflow_job" {
		return response(204)
	}
	var workflow workflowEvent
	if err := json.Unmarshal(body, &workflow); err != nil {
		return response(400)
	}
	repository := strings.ToLower(workflow.Repository.FullName)
	if !r.allows(repository, workflow.Repository.ID) {
		return response(204)
	}
	if r.Provider == "github" && workflow.Installation.ID != r.InstallationID {
		return response(204)
	}
	if a.ec2 != nil && workflow.Action == "completed" {
		return a.jobCompleted(ctx, name, workflow)
	}
	if workflow.Action != "queued" || workflow.Job.ID <= 0 {
		return response(204)
	}
	p, ok := a.matchProfile(r, workflow.Job.Labels)
	if !ok {
		return response(204)
	}
	if !functionDomain.MatchString(req.RequestContext.DomainName) {
		return response(400)
	}
	callbackURL := "https://" + req.RequestContext.DomainName
	a.rememberCallback(ctx, callbackURL)
	now := time.Now()
	j := job{
		ID:          digest(fmt.Sprintf("%s/%d/%d/%d", name, workflow.Repository.ID, workflow.Job.ID, workflow.Job.Attempt)),
		Route:       name,
		RepoID:      workflow.Repository.ID,
		JobID:       workflow.Job.ID,
		Repository:  repository,
		Profile:     p,
		CallbackURL: callbackURL,
		Ticket:      randomTicket(),
		ClientToken: randomTicket(),
		Pending:     pendingLaunch,
		NextAttempt: now.Unix(),
		LaunchBy:    now.Add(launchWindow).Unix(),
		Expires:     now.Add(7 * 24 * time.Hour).Unix(),
	}
	created, err := a.jobs.create(ctx, j)
	if err != nil {
		return failed("save launch request", err)
	}
	if created {
		quick, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := a.launch(quick, j); err != nil {
			log.Printf("launch %s will be retried: %v", j.ID, err)
		}
	}
	return response(202)
}

func (a *app) matchProfile(r route, requested []string) (profile, bool) {
	var selected profile
	matches := 0
	for _, name := range r.Profiles {
		p, ok := a.Profiles[name]
		if !ok || p.Provider != r.Provider || len(requested) == 0 {
			continue
		}
		// The profile name is an explicit runs-on label, preventing a generic
		// self-hosted or hosted label from turning into an ECS launch.
		foundName := false
		allMatch := true
		for _, label := range requested {
			if r.Provider == "github" {
				label = strings.ToLower(label)
			}
			foundName = foundName || label == name
			allMatch = allMatch && slices.Contains(p.Labels, label)
		}
		if foundName && allMatch {
			selected = p
			selected.Name = name
			matches++
		}
	}
	if matches == 0 {
		return a.defaultProfile(r, requested)
	}
	return selected, matches == 1
}

// defaultProfile lets a route opt in to serving jobs that do not name a
// profile, such as a bare `runs-on: self-hosted`. Every requested label must
// still be one of the profile's labels.
func (a *app) defaultProfile(r route, requested []string) (profile, bool) {
	p, ok := a.Profiles[r.DefaultProfile]
	if r.DefaultProfile == "" || !ok || p.Provider != r.Provider || !slices.Contains(r.Profiles, r.DefaultProfile) || len(requested) == 0 {
		return profile{}, false
	}
	for _, label := range requested {
		if r.Provider == "github" {
			label = strings.ToLower(label)
		}
		if !slices.Contains(p.Labels, label) {
			return profile{}, false
		}
	}
	p.Name = r.DefaultProfile
	return p, true
}

func requestBody(req events.LambdaFunctionURLRequest, limit int) ([]byte, bool) {
	if req.IsBase64Encoded {
		if len(req.Body) > base64.StdEncoding.EncodedLen(limit) {
			return nil, false
		}
		body, err := base64.StdEncoding.DecodeString(req.Body)
		return body, err == nil && len(body) <= limit
	}
	return []byte(req.Body), len(req.Body) <= limit
}

func validSignature(body []byte, secret, signature string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func randomTicket() string {
	bytes := make([]byte, 32)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

// rememberCallback keeps the Function URL for the scheduled backfill. It is
// written once per warm Lambda; a failure only delays the backfill.
func (a *app) rememberCallback(ctx context.Context, url string) {
	a.callbackMu.Lock()
	defer a.callbackMu.Unlock()
	if a.callbackSaved == url {
		return
	}
	if err := a.jobs.rememberCallback(ctx, url); err != nil {
		log.Printf("save callback URL: %v", err)
		return
	}
	a.callbackSaved = url
}
