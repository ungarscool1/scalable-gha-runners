package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	pullTimeout     = 35 * time.Second
	pullListTimeout = 20 * time.Second // leaves time to read the jobs
	pullMaxRepos    = 40
	pullMaxRuns     = 60
	pullMaxPages    = 10 // pages of one list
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
func (a *app) pullRoute(ctx context.Context, name string, r route, known map[int64]job) (queued, running int, failed error) {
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
		now := time.Now()
		request, waits := known[j.ID]
		if waits && request.backingOff(now) {
			continue // an instance would only start to wait for the next attempt
		}
		queued++
		if waits || added >= pullMaxRequests {
			continue
		}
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
// serves. After an error it also returns the jobs it could read.
func (a *app) listJobs(ctx context.Context, r route) ([]githubJob, error) {
	return a.listJobsAt(ctx, r, time.Now())
}

type githubRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Archived bool   `json:"archived"`
}

type githubRun struct {
	ID int64 `json:"id"`

	repo githubRepository
}

// listJobsAt goes on after an error, so that one failing repository does not
// hide the others. The minute selects where the lists start.
func (a *app) listJobsAt(ctx context.Context, r route, now time.Time) ([]githubJob, error) {
	token, err := a.actionsToken(ctx, r, "read")
	if err != nil {
		return nil, err
	}
	runs, failed := a.listRuns(ctx, token, r, int(now.Unix()/60))
	var found []githubJob
	for _, run := range runs {
		list, err := githubList[githubJob](ctx, a, token, fmt.Sprintf("%s/runs/%d/jobs?", actionsPath(run.repo.FullName), run.ID), "jobs", 100)
		for _, j := range list {
			j.RepoID, j.Repository = run.repo.ID, run.repo.FullName
			found = append(found, j)
		}
		failed = errors.Join(failed, err)
		if stopsPull(ctx, err) {
			break
		}
	}
	return uniqueByID(found, func(j githubJob) int64 { return j.ID }), failed
}

// listRuns returns the active runs whose jobs this pull reads. It has its own
// deadline: when GitHub is slow, the jobs of the runs found in time are still
// read. It returns no run when reading their jobs is pointless.
func (a *app) listRuns(ctx context.Context, token string, r route, turn int) ([]githubRun, error) {
	listing, cancel := context.WithTimeout(ctx, pullListTimeout)
	defer cancel()
	repos, failed := a.listRepositories(listing, token, r)
	if stopsPull(ctx, failed) {
		return nil, failed
	}
	repos, turn = window("repositories", repos, pullMaxRepos, turn)

	var runs []githubRun
list:
	for _, repo := range repos {
		for _, status := range []string{"queued", "in_progress"} {
			page, err := githubList[githubRun](listing, a, token, actionsPath(repo.FullName)+"/runs?status="+status+"&", "workflow_runs", 50)
			for _, run := range page {
				run.repo = repo
				runs = append(runs, run)
			}
			failed = errors.Join(failed, err)
			if stopsPull(ctx, err) {
				return nil, failed
			}
			if stopsPull(listing, err) {
				break list
			}
		}
	}
	// A run may change status between two requests.
	runs = uniqueByID(runs, func(run githubRun) int64 { return run.ID })
	runs, _ = window("active runs", runs, pullMaxRuns, turn)
	return runs, failed
}

// listRepositories returns the repositories the route serves, with their names
// in lower case.
func (a *app) listRepositories(ctx context.Context, token string, r route) ([]githubRepository, error) {
	list, err := githubList[githubRepository](ctx, a, token, "/installation/repositories?", "repositories", 100)
	var served []githubRepository
	for _, repo := range list {
		repo.FullName = strings.ToLower(repo.FullName)
		if !repo.Archived && r.allows(repo.FullName, repo.ID) {
			served = append(served, repo)
		}
	}
	return uniqueByID(served, func(repo githubRepository) int64 { return repo.ID }), err
}

// githubList reads every page of the list that GitHub returns under key. The
// path ends with "?" or "&". After an error it also returns the entries read
// so far.
func githubList[T any](ctx context.Context, a *app, token, path, key string, perPage int) ([]T, error) {
	var all []T
	for page := 1; page <= pullMaxPages; page++ {
		var body map[string]json.RawMessage
		if err := a.githubGet(ctx, token, fmt.Sprintf("%sper_page=%d&page=%d", path, perPage, page), &body); err != nil {
			return all, err
		}
		var entries []T
		if err := json.Unmarshal(body[key], &entries); err != nil {
			return all, fmt.Errorf("read %s of %s: %w", key, path, err)
		}
		all = append(all, entries...)
		if len(entries) < perPage {
			return all, nil
		}
	}
	log.Printf("read only the first %d pages of %s", pullMaxPages, path)
	return all, nil
}

// uniqueByID sorts the items by ID, which gives window a stable order, and
// drops the duplicates of a list that changed between two pages.
func uniqueByID[T any](items []T, id func(T) int64) []T {
	slices.SortFunc(items, func(x, y T) int { return cmp.Compare(id(x), id(y)) })
	return slices.CompactFunc(items, func(x, y T) bool { return id(x) == id(y) })
}

// window returns at most limit items. When there are more, successive turns
// return successive windows, until every item had its turn: that is a round.
// Each round starts one item further inside the windows, even when one window
// holds all the items, so that a pull that runs out of time does not always
// miss the same ones.
//
// It also returns the turn for a list that depends on the selected items. With
// the same turn for both, one selection could always meet the same part of that
// list. The returned turn changes with the rounds, and is one higher each time
// the same selection comes back in the same order.
func window[T any](what string, items []T, limit, turn int) ([]T, int) {
	if len(items) == 0 {
		return nil, turn
	}
	if len(items) > limit {
		log.Printf("%d %s, this pull reads %d and the next ones read the others", len(items), what, limit)
	}
	windows := (len(items) + limit - 1) / limit
	start, round := turn%windows*limit, turn/windows
	selected := make([]T, min(len(items), limit))
	for i := range selected {
		selected[i] = items[(start+(round+i)%len(selected))%len(items)]
	}
	return selected, round%len(selected) + round/len(selected)
}

// stopsPull tells whether the next requests with ctx would fail like this one.
func stopsPull(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	var failure *githubError
	return ctx.Err() != nil || errors.As(err, &failure) && (failure.Status == http.StatusUnauthorized || failure.RateLimited)
}
