package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// AWS may reclaim a Spot instance with two minutes' notice. GitHub then fails
// or cancels the job and never retries it, so the controller asks for a re-run.
// That run sends a new `queued` webhook, which starts another instance.
const (
	pendingRerun = "rerun"
	// A job that keeps losing its instance is left to the user.
	maxRerunAttempt = 3
)

var ec2RunnerName = regexp.MustCompile(`^ec2-(i-[0-9a-f]{17})-[0-9a-f]{12}$`)

func interruptionKey(instanceID string) string { return "interrupted#" + instanceID }

func (a *app) interrupted(ctx context.Context, instanceID string) (bool, error) {
	record, err := a.jobs.get(ctx, interruptionKey(instanceID))
	return record.ID != "", err
}

// jobCompleted plans the re-run of a job that ended on a reclaimed instance.
func (a *app) jobCompleted(ctx context.Context, name string, w workflowEvent) events.LambdaFunctionURLResponse {
	runner := ec2RunnerName.FindStringSubmatch(w.Job.RunnerName)
	if runner == nil || (w.Job.Conclusion != "failure" && w.Job.Conclusion != "cancelled") {
		return response(204)
	}
	reclaimed, err := a.interrupted(ctx, runner[1])
	if err != nil {
		return failed("read Spot interruption", err)
	}
	if !reclaimed {
		return response(204)
	}
	repository := strings.ToLower(w.Repository.FullName)
	if w.Job.Attempt >= maxRerunAttempt {
		log.Printf("job %d of %s lost its Spot instance again, no re-run after %d attempts", w.Job.ID, repository, w.Job.Attempt)
		return response(204)
	}
	now := time.Now()
	_, err = a.jobs.create(ctx, job{
		ID:          digest(fmt.Sprintf("%s/%d/%d/rerun", name, w.Repository.ID, w.Job.ID)),
		Route:       name,
		RepoID:      w.Repository.ID,
		Repository:  repository,
		JobID:       w.Job.ID,
		RunID:       w.Job.RunID,
		Attempt:     w.Job.Attempt,
		Pending:     pendingRerun,
		NextAttempt: now.Unix(),
		LaunchBy:    now.Add(launchWindow).Unix(),
		Expires:     now.Add(7 * 24 * time.Hour).Unix(),
	})
	if err != nil {
		return failed("save re-run request", err)
	}
	log.Printf("job %d of %s lost its Spot instance %s, it will run again", w.Job.ID, repository, runner[1])
	return response(202)
}

// rerun asks GitHub to run the job again. GitHub refuses while other jobs of
// the workflow run are active, so the scheduled retry waits for them.
func (a *app) rerun(ctx context.Context, j job) error {
	now := time.Now().Unix()
	acquired, err := a.jobs.lease(ctx, j, now)
	if err != nil || !acquired {
		return err
	}
	r, ok := a.Routes[j.Route]
	if !ok || now >= j.LaunchBy {
		log.Printf("gave up on the re-run of job %d of %s", j.JobID, j.Repository)
		return a.jobs.finish(ctx, j.ID, pendingRerun)
	}
	token, err := a.actionsToken(ctx, r, "write")
	if err != nil {
		return fmt.Errorf("the GitHub App needs the Actions write permission: %w", err)
	}
	owner, repo, _ := strings.Cut(j.Repository, "/")
	base := fmt.Sprintf("/repos/%s/%s/actions/", url.PathEscape(owner), url.PathEscape(repo))
	var run struct {
		Status  string `json:"status"`
		Attempt int64  `json:"run_attempt"`
	}
	if _, err := a.githubDo(ctx, http.MethodGet, token, fmt.Sprintf("%sruns/%d", base, j.RunID), nil, &run, http.StatusOK); err != nil {
		return err
	}
	if run.Attempt > j.Attempt {
		log.Printf("job %d of %s was already run again", j.JobID, j.Repository)
		return a.jobs.finish(ctx, j.ID, pendingRerun)
	}
	if run.Status != "completed" {
		return nil
	}
	if err := a.githubPost(ctx, token, fmt.Sprintf("%sjobs/%d/rerun", base, j.JobID), nil, nil); err != nil {
		return err
	}
	log.Printf("asked GitHub to run job %d of %s again", j.JobID, j.Repository)
	return a.jobs.finish(ctx, j.ID, pendingRerun)
}
