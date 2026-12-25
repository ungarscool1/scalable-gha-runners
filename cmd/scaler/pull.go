package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	pullTimeout     = 35 * time.Second
	pullMaxRepos    = 40
	pullMaxRuns     = 60
	pullMaxRequests = 50 // jobs one pull adds to the queue
)

// githubJob is a job of a workflow run that is not completed.
type githubJob struct {
	ID         int64    `json:"id"`
	RunID      int64    `json:"run_id"`
	Attempt    int64    `json:"run_attempt"`
	Status     string   `json:"status"`
	Conclusion string   `json:"conclusion"`
	RunnerName string   `json:"runner_name"`
	Labels     []string `json:"labels"`

	RepoID     int64  `json:"-"`
	Repository string `json:"-"`
}

// pull reads the active workflow runs of every route. It queues the jobs that
// wait for a runner, starts instances for them, and plans the re-run of the
// jobs that a reclaimed instance is about to lose.
func (a *app) pull(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()
	known, err := a.jobs.waiting(ctx)
	if err != nil {
		return err
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		queued int
		active int
		failed error
	)
	for name, r := range a.Routes {
		wg.Go(func() {
			waiting, running, err := a.pullRoute(ctx, name, r, known)
			mu.Lock()
			defer mu.Unlock()
			queued += waiting
			active += running
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("route %s: %w", name, err))
			}
		})
	}
	wg.Wait()
	if queued > 0 {
		failed = errors.Join(failed, a.ec2.grow(ctx, queued+active))
	}
	return failed
}

// pullRoute returns the number of jobs that wait for an instance and the number
// that run on one. When GitHub fails halfway, the jobs already read are still
// served.
func (a *app) pullRoute(ctx context.Context, name string, r route, known map[int64]bool) (queued, running int, failed error) {
	jobs, failed := a.listJobs(ctx, r)
	// The oldest jobs come first when there are more than one pull may add.
	slices.SortFunc(jobs, func(x, y githubJob) int { return cmp.Compare(x.ID, y.ID) })
	added := 0
	for _, j := range jobs {
		if j.Status != "queued" {
			if j.Status == "in_progress" && ec2RunnerName.MatchString(j.RunnerName) {
				running++
			}
			if err := a.planRerun(ctx, name, j); err != nil {
				failed = errors.Join(failed, err)
			}
			continue
		}
		p, ok := a.matchProfile(r, j.Labels)
		if !ok {
			continue
		}
		queued++
		if known[j.ID] || added >= pullMaxRequests {
			continue
		}
		now := time.Now()
		created, err := a.jobs.create(ctx, job{
			ID:          fmt.Sprintf("%s/%d", name, j.ID),
			Route:       name,
			RepoID:      j.RepoID,
			Repository:  j.Repository,
			JobID:       j.ID,
			Profile:     p.Name,
			Pending:     pendingLaunch,
			NextAttempt: now.Unix(),
			Expires:     now.Add(retention).Unix(),
		})
		if err != nil {
			return queued, running, errors.Join(failed, err)
		}
		if created {
			added++
		}
	}
	if added > 0 {
		log.Printf("queued %d jobs of route %s", added, name)
	}
	return queued, running, failed
}

// listJobs returns the jobs of the active runs in the repositories the route
// serves. After an error it also returns the jobs read so far.
func (a *app) listJobs(ctx context.Context, r route) ([]githubJob, error) {
	token, err := a.actionsToken(ctx, r, "read")
	if err != nil {
		return nil, err
	}
	var installation struct {
		Repositories []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
		} `json:"repositories"`
	}
	if err := a.githubGet(ctx, token, "/installation/repositories?per_page=100", &installation); err != nil {
		return nil, err
	}
	var found []githubJob
	seen := map[int64]bool{} // a run may change status between two requests
	repos := 0
	for _, repo := range installation.Repositories {
		name := strings.ToLower(repo.FullName)
		if repo.Archived || !r.allows(name, repo.ID) {
			continue
		}
		if repos++; repos > pullMaxRepos {
			return found, fmt.Errorf("more than %d repositories, the others are ignored", pullMaxRepos)
		}
		for _, status := range []string{"queued", "in_progress"} {
			var list struct {
				Runs []struct {
					ID int64 `json:"id"`
				} `json:"workflow_runs"`
			}
			if err := a.githubGet(ctx, token, actionsPath(name)+"/runs?per_page=50&status="+status, &list); err != nil {
				return found, err
			}
			for _, run := range list.Runs {
				if seen[run.ID] {
					continue
				}
				if seen[run.ID] = true; len(seen) > pullMaxRuns {
					return found, fmt.Errorf("more than %d active runs, the others wait", pullMaxRuns)
				}
				var page struct {
					Jobs []githubJob `json:"jobs"`
				}
				if err := a.githubGet(ctx, token, fmt.Sprintf("%s/runs/%d/jobs?per_page=100", actionsPath(name), run.ID), &page); err != nil {
					return found, err
				}
				for _, j := range page.Jobs {
					j.RepoID, j.Repository = repo.ID, name
					found = append(found, j)
				}
			}
		}
	}
	return found, nil
}
