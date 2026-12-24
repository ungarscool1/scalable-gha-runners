package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"time"
)

// AWS may reclaim a Spot instance with two minutes' notice. GitHub then fails
// or cancels the job and never retries it, so the controller asks for a re-run.
// The next pull finds the new job in the queue and starts another instance.
const (
	pendingLaunch = "launch"
	pendingRerun  = "rerun"
	// A job that keeps losing its instance is left to the user.
	maxRerunAttempt = 3
	// The other jobs of the workflow run must end first, one at a time.
	rerunWindow = 6 * time.Hour
)

var ec2RunnerName = regexp.MustCompile(`^ec2-(i-[0-9a-f]{17})-[0-9a-f]{12}$`)

func interruptionKey(instanceID string) string { return "interrupted#" + instanceID }

// planRerun remembers a job that is running, or just ended badly, on an
// instance that AWS reclaims. Whether it needs a re-run is decided at its end.
func (a *app) planRerun(ctx context.Context, name string, j githubJob) error {
	runner := ec2RunnerName.FindStringSubmatch(j.RunnerName)
	if runner == nil || j.Conclusion == "success" || j.Conclusion == "skipped" {
		return nil
	}
	reclaimed, err := a.jobs.interrupted(ctx, runner[1])
	if err != nil || !reclaimed {
		return err
	}
	now := time.Now()
	created, err := a.jobs.create(ctx, job{
		ID:          digest(fmt.Sprintf("%s/%d/%d/rerun", name, j.RepoID, j.ID)),
		Route:       name,
		RepoID:      j.RepoID,
		Repository:  j.Repository,
		JobID:       j.ID,
		RunID:       j.RunID,
		Attempt:     j.Attempt,
		Pending:     pendingRerun,
		NextAttempt: now.Unix(),
		RerunBy:     now.Add(rerunWindow).Unix(),
		Expires:     now.Add(7 * 24 * time.Hour).Unix(),
	})
	if created {
		log.Printf("job %d of %s is on the reclaimed instance %s", j.ID, j.Repository, runner[1])
	}
	return err
}

func (a *app) runReruns(ctx context.Context) error {
	reruns, err := a.jobs.due(ctx, pendingRerun, time.Now().Unix())
	if err != nil {
		return err
	}
	for _, j := range reruns {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 7*time.Second {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := a.rerun(attempt, j); err != nil {
			log.Printf("re-run of job %d of %s will be retried: %v", j.JobID, j.Repository, err)
		}
		cancel()
	}
	return nil
}

// rerun asks GitHub to run a lost job again. GitHub refuses while other jobs of
// the workflow run are active, so the next pulls try until it is completed.
func (a *app) rerun(ctx context.Context, j job) error {
	now := time.Now().Unix()
	acquired, err := a.jobs.lease(ctx, j, now)
	if err != nil || !acquired {
		return err
	}
	done := func(reason string) error {
		log.Printf("job %d of %s: %s", j.JobID, j.Repository, reason)
		return a.jobs.finish(ctx, j.ID, pendingRerun)
	}
	r, ok := a.Routes[j.Route]
	if !ok || now >= j.RerunBy {
		return done("gave up on the re-run")
	}
	token, err := a.actionsToken(ctx, r, "write")
	if err != nil {
		return fmt.Errorf("the GitHub App needs the Actions write permission: %w", err)
	}
	var lost githubJob
	jobPath := fmt.Sprintf("%s/jobs/%d", actionsPath(j.Repository), j.JobID)
	if err := a.githubGet(ctx, token, jobPath, &lost); err != nil {
		return err
	}
	if lost.Status != "completed" {
		return nil
	}
	if lost.Conclusion != "failure" && lost.Conclusion != "cancelled" {
		return done("ended before its Spot instance, no re-run needed")
	}
	if j.Attempt >= maxRerunAttempt {
		return done(fmt.Sprintf("lost its Spot instance again, no re-run after %d attempts", j.Attempt))
	}
	var run struct {
		Status  string `json:"status"`
		Attempt int64  `json:"run_attempt"`
	}
	if err := a.githubGet(ctx, token, fmt.Sprintf("%s/runs/%d", actionsPath(j.Repository), j.RunID), &run); err != nil {
		return err
	}
	if run.Attempt > j.Attempt {
		return done("was already run again")
	}
	if run.Status != "completed" {
		return nil
	}
	if err := a.githubPost(ctx, token, jobPath+"/rerun", nil, nil); err != nil {
		return err
	}
	return done("asked GitHub to run it again")
}
