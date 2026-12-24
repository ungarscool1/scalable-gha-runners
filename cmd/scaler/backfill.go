package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	backfillEvery      = 180 // seconds between two scans of one route
	backfillPerSweep   = 50  // jobs added by one scan
	backfillMaxRepos   = 40
	backfillMaxRuns    = 60
	backfillRunTimeout = 25 * time.Second
)

// A job can stay queued on GitHub without a launch request, for example after
// a webhook that never arrived. The backfill adds the missing requests.
type queuedJob struct {
	ID         int64
	Attempt    int64
	RepoID     int64
	Repository string
	Labels     []string
}

// planBackfill returns at most limit queued jobs that have no request yet.
func planBackfill(queued []queuedJob, waiting map[int64]bool, limit int) []queuedJob {
	var missing []queuedJob
	for _, q := range queued {
		if !waiting[q.ID] && len(missing) < limit {
			missing = append(missing, q)
		}
	}
	return missing
}

func (a *app) backfillQueued(ctx context.Context) {
	for name, r := range a.Routes {
		due, err := a.jobs.claimSweep(ctx, "backfill-"+name, time.Now().Unix(), backfillEvery)
		if err != nil || !due {
			if err != nil {
				log.Printf("backfill check for route %s: %v", name, err)
			}
			continue
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < backfillRunTimeout+5*time.Second {
			return
		}
		step, cancel := context.WithTimeout(ctx, backfillRunTimeout)
		count, err := a.backfillRoute(step, name, r)
		cancel()
		if err != nil {
			log.Printf("backfill for route %s: %v", name, err)
		} else if count > 0 {
			log.Printf("added %d jobs that GitHub still shows as queued on route %s", count, name)
		}
	}
}

func (a *app) backfillRoute(ctx context.Context, name string, r route) (int, error) {
	list, err := a.listQueued(ctx, r)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	waiting, err := a.jobs.waiting(ctx)
	if err != nil {
		return 0, err
	}
	var matching []queuedJob
	profiles := map[int64]profile{}
	for _, q := range list {
		if p, ok := a.matchProfile(r, q.Labels); ok {
			matching = append(matching, q)
			profiles[q.ID] = p
		}
	}
	count := 0
	for _, q := range planBackfill(matching, waiting, backfillPerSweep) {
		j := job{
			// The time bucket lets a later scan ask again for a job whose
			// request expired.
			ID:          digest(fmt.Sprintf("%s/%d/%d/%d/backfill/%d", name, q.RepoID, q.ID, q.Attempt, now.Unix()/backfillEvery)),
			Route:       name,
			RepoID:      q.RepoID,
			JobID:       q.ID,
			Repository:  q.Repository,
			Profile:     profiles[q.ID],
			Pending:     pendingLaunch,
			NextAttempt: now.Unix(),
			LaunchBy:    now.Add(launchWindow).Unix(),
			Expires:     now.Add(7 * 24 * time.Hour).Unix(),
		}
		created, err := a.jobs.create(ctx, j)
		if err != nil {
			return count, err
		}
		if created {
			count++
		}
	}
	return count, nil
}

// listQueued returns the queued jobs of the repositories the route serves.
func (a *app) listQueued(ctx context.Context, r route) ([]queuedJob, error) {
	if a.queuedJobs != nil {
		return a.queuedJobs(ctx, r)
	}
	token, err := a.actionsToken(ctx, r, "read")
	if err != nil {
		return nil, err
	}
	var repos struct {
		Repositories []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if _, err := a.githubDo(ctx, http.MethodGet, token, "/installation/repositories?per_page=100", nil, &repos, http.StatusOK); err != nil {
		return nil, err
	}
	var queued []queuedJob
	seen := map[int64]bool{}
	runs := 0
	checked := 0
	for _, repo := range repos.Repositories {
		name := strings.ToLower(repo.FullName)
		if !r.allows(name, repo.ID) {
			continue
		}
		if checked++; checked > backfillMaxRepos {
			break
		}
		owner, short, _ := strings.Cut(repo.FullName, "/")
		for _, status := range []string{"queued", "in_progress"} {
			var list struct {
				Runs []struct {
					ID int64 `json:"id"`
				} `json:"workflow_runs"`
			}
			path := fmt.Sprintf("/repos/%s/%s/actions/runs?status=%s&per_page=50", url.PathEscape(owner), url.PathEscape(short), status)
			if _, err := a.githubDo(ctx, http.MethodGet, token, path, nil, &list, http.StatusOK); err != nil {
				return queued, err
			}
			for _, run := range list.Runs {
				if runs++; runs > backfillMaxRuns {
					return queued, nil
				}
				var jobs struct {
					Jobs []struct {
						ID      int64    `json:"id"`
						Attempt int64    `json:"run_attempt"`
						Status  string   `json:"status"`
						Labels  []string `json:"labels"`
					} `json:"jobs"`
				}
				path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?filter=latest&per_page=100", url.PathEscape(owner), url.PathEscape(short), run.ID)
				if _, err := a.githubDo(ctx, http.MethodGet, token, path, nil, &jobs, http.StatusOK); err != nil {
					return queued, err
				}
				for _, j := range jobs.Jobs {
					if j.Status != "queued" || seen[j.ID] {
						continue
					}
					seen[j.ID] = true
					queued = append(queued, queuedJob{ID: j.ID, Attempt: j.Attempt, RepoID: repo.ID, Repository: name, Labels: j.Labels})
				}
			}
		}
	}
	return queued, nil
}
