package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

const (
	repositories = "/installation/repositories?per_page=100&page=1"
	queuedRuns   = "/repos/lcp/app/actions/runs?status=queued&per_page=50&page=1"
	activeRuns   = "/repos/lcp/app/actions/runs?status=in_progress&per_page=50&page=1"
	runJobs      = "/repos/lcp/app/actions/runs/7/jobs?per_page=100&page=1"
)

// firstTurn is a minute that starts every list of these tests at its first entry.
var firstTurn = time.Unix(0, 0)

func scheduled(t *testing.T, a *app) {
	t.Helper()
	if err := a.handle(context.Background(), events.CloudWatchEvent{DetailType: "Scheduled Event"}); err != nil {
		t.Fatal(err)
	}
}

func TestPullQueuesJobsAndGrowsTheGroup(t *testing.T) {
	a, store, group, github := ec2TestApp(t, nil)
	// The stub has no reply for the last two repositories, which must be skipped.
	github.replies[repositories] = `{"repositories":[
		{"id":2,"full_name":"other/repo"},{"id":3,"full_name":"lcp/old","archived":true},{"id":1,"full_name":"LCP/App"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[]}`
	github.replies[activeRuns] = `{"workflow_runs":[]}`
	scheduled(t, a)
	if len(group.resized) != 0 || len(store.created) != 0 {
		t.Fatalf("resized to %v for %v without a job", group.resized, store.created)
	}

	// The run is listed twice when its status changes between the requests.
	github.replies[queuedRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[activeRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[runJobs] = `{"jobs":[
		{"id":23,"run_id":7,"run_attempt":1,"status":"queued","labels":["LCP-Ubuntu-24.04"]},
		{"id":21,"run_id":7,"run_attempt":1,"status":"queued","labels":["self-hosted","lcp-ubuntu-latest"]},
		{"id":22,"run_id":7,"run_attempt":1,"status":"queued","labels":["ubuntu-latest"]},
		{"id":20,"run_id":7,"run_attempt":1,"status":"in_progress","labels":["lcp-ubuntu-latest"],"runner_name":"ec2-` + testInstance + `-0123456789ab"}]}`
	group.desired = 1 // runs job 20
	scheduled(t, a)
	if len(store.created) != 2 || store.created[0].JobID != 21 || store.created[1].JobID != 23 || !slices.Equal(group.resized, []int32{3}) {
		t.Fatalf("queued %+v, resized to %v", store.created, group.resized)
	}
	if j := store.created[1]; j.ID != "lcp/23" || j.Profile != "lcp-ubuntu-24.04" || j.Repository != "lcp/app" || j.RepoID != 1 || j.Pending != pendingLaunch {
		t.Fatalf("unexpected request %+v", j)
	}

	// Known jobs are not queued again, but still replace a missing instance.
	store.pending = store.created
	group.desired = 2
	scheduled(t, a)
	if len(store.created) != 2 || group.desired != 3 {
		t.Fatalf("queued %d requests, capacity %d", len(store.created), group.desired)
	}

	// Jobs read before a GitHub failure are still served.
	delete(github.replies, activeRuns)
	group.desired = 0
	scheduled(t, a)
	if group.desired != 3 {
		t.Fatalf("a partial failure must not stop the start: capacity %d", group.desired)
	}
}

func TestSpotInterruptionRunsTheJobAgain(t *testing.T) {
	a, store, group, github := ec2TestApp(t, map[int64]string{2: "queued"})
	ctx := context.Background()
	github.replies[repositories] = `{"repositories":[{"id":1,"full_name":"lcp/app"}]}`
	github.replies[queuedRuns] = `{"workflow_runs":[]}`
	github.replies[activeRuns] = `{"workflow_runs":[{"id":7}]}`
	github.replies[runJobs] = `{"jobs":[
		{"id":1,"run_id":7,"run_attempt":1,"status":"in_progress","runner_name":"ec2-` + testInstance + `-0123456789ab"},
		{"id":3,"run_id":7,"run_attempt":1,"status":"completed","conclusion":"success","runner_name":"ec2-` + testInstance + `-0123456789ac"},
		{"id":4,"run_id":7,"run_attempt":1,"status":"in_progress","runner_name":"ec2-i-0fedcba9876543210-0123456789ab"}]}`
	scheduled(t, a)
	if len(store.created) != 0 {
		t.Fatalf("a healthy instance planned a re-run: %v", store.created)
	}

	// The notice alone must find the job, while it is still running.
	notice := events.CloudWatchEvent{
		DetailType: "EC2 Spot Instance Interruption Warning",
		Detail:     json.RawMessage(`{"instance-id":"` + testInstance + `"}`),
	}
	if err := a.handle(ctx, notice); err != nil || store.reclaimed != testInstance {
		t.Fatalf("notice not recorded: %v %q", err, store.reclaimed)
	}
	if len(store.created) != 1 || store.created[0].JobID != 1 || store.created[0].Pending != pendingRerun {
		t.Fatalf("planned %+v, want only the running job of the instance", store.created)
	}

	const jobPath, runPath = "/repos/lcp/app/actions/jobs/1", "/repos/lcp/app/actions/runs/7"
	for _, test := range []struct {
		name, job, run   string
		attempt          int64
		reruns, finished int
	}{
		{"job still running", `{"status":"in_progress"}`, ``, 1, 0, 0},
		{"job ended in time", `{"status":"completed","conclusion":"success"}`, ``, 1, 0, 1},
		{"run still active", `{"status":"completed","conclusion":"failure"}`, `{"status":"in_progress","run_attempt":1}`, 1, 0, 0},
		{"run already restarted", `{"status":"completed","conclusion":"failure"}`, `{"status":"completed","run_attempt":2}`, 1, 0, 1},
		{"last attempt", `{"status":"completed","conclusion":"failure"}`, `{"status":"completed","run_attempt":3}`, maxRerunAttempt, 0, 1},
		{"job lost", `{"status":"completed","conclusion":"cancelled"}`, `{"status":"completed","run_attempt":1}`, 1, 1, 1},
	} {
		github.replies[jobPath], github.replies[runPath] = test.job, test.run
		github.reruns, store.finished = 0, 0
		j := store.created[0]
		j.Attempt = test.attempt
		if err := a.rerun(ctx, j); err != nil || github.reruns != test.reruns || store.finished != test.finished {
			t.Errorf("%s: err=%v reruns=%d finished=%d", test.name, err, github.reruns, store.finished)
		}
	}

	// The reclaimed instance leaves without taking the next job.
	store.pending = []job{a.testJob(t, 2, "lcp-ubuntu-latest")}
	got, err := a.handleEC2Worker(ctx, ec2Request{Action: ec2Next, InstanceID: testInstance})
	if err != nil || got != (ec2Response{Draining: true}) || len(group.terminated) != 1 {
		t.Fatalf("reclaimed instance got %+v err=%v", got, err)
	}
}

// githubPages serves lists of any length, page by page. Repository n is
// lcp/n, its runs are n*1000+1 and up, and the jobs of a run are run*1000+1 and
// up.
type githubPages struct {
	repos, runs, jobs int
	shift             int                       // entries that move to the next page between two requests
	failures          map[string]*http.Response // by path
	slow              string                    // this path takes a minute
	requests          []string                  // paths of the lists read
}

func (s *githubPages) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		return githubReply(http.StatusCreated, `{"token":"installation-token"}`), nil
	}
	path, query := req.URL.Path, req.URL.Query()
	s.requests = append(s.requests, path)
	if path == s.slow {
		select {
		case <-time.After(time.Minute):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	if res, ok := s.failures[path]; ok {
		return res, nil
	}
	var repo, run, first, count int
	var key, entry string
	if path == "/installation/repositories" {
		key, entry, count = "repositories", `{"id":%[1]d,"full_name":"lcp/%[1]d"}`, s.repos
	} else if n, _ := fmt.Sscanf(path, "/repos/lcp/%d/actions/runs/%d/jobs", &repo, &run); n == 2 {
		key, entry, first, count = "jobs", `{"id":%d,"status":"queued","labels":["lcp-ubuntu-latest"]}`, run*1000, s.jobs
	} else if key, entry, first = "workflow_runs", `{"id":%d}`, repo*1000; query.Get("status") == "queued" {
		count = s.runs
	}
	size, _ := strconv.Atoi(query.Get("per_page"))
	page, _ := strconv.Atoi(query.Get("page"))
	var entries []string
	for i := max((page-1)*size-s.shift, 0); i < count && len(entries) < size; i++ {
		entries = append(entries, fmt.Sprintf(entry, first+i+1))
	}
	return githubReply(http.StatusOK, fmt.Sprintf(`{"%s":[%s]}`, key, strings.Join(entries, ","))), nil
}

// jobReads returns the runs whose jobs were read, in order.
func (s *githubPages) jobReads() []string {
	return slices.DeleteFunc(slices.Clone(s.requests), func(path string) bool { return !strings.HasSuffix(path, "/jobs") })
}

// listedRepositories returns the paths of the run lists that were read, in order.
func (s *githubPages) listedRepositories() []string {
	return slices.Compact(slices.DeleteFunc(slices.Clone(s.requests), func(path string) bool { return !strings.HasSuffix(path, "/runs") }))
}

func githubReply(status int, body string, headers ...string) *http.Response {
	res := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	for i := 0; i+1 < len(headers); i += 2 {
		res.Header.Set(headers[i], headers[i+1])
	}
	return res
}

func pagesTestApp(t *testing.T, github *githubPages) (*app, *queueStore) {
	t.Helper()
	a, store, _, _ := ec2TestApp(t, nil)
	a.http = &http.Client{Transport: github}
	return a, store
}

func TestPullGoesOnAfterAFailingRepository(t *testing.T) {
	for name, failure := range map[string]*http.Response{
		"outage":    githubReply(http.StatusInternalServerError, ""),
		"forbidden": githubReply(http.StatusForbidden, "", "X-RateLimit-Remaining", "4999"),
		"missing":   githubReply(http.StatusNotFound, ""),
	} {
		for _, path := range []string{"/repos/lcp/1/actions/runs", "/repos/lcp/1/actions/runs/1001/jobs"} {
			github := &githubPages{repos: 2, runs: 1, jobs: 1, failures: map[string]*http.Response{path: failure}}
			a, store := pagesTestApp(t, github)
			err := a.pull(context.Background())
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("%s: the failure of %s is not reported: %v", name, path, err)
			}
			if len(store.created) != 1 || store.created[0].JobID != 2001001 || store.created[0].Repository != "lcp/2" {
				t.Errorf("%s of %s: queued %+v, want the job of the second repository", name, path, store.created)
			}
		}
	}
}

func TestPullStopsWhenGoingOnIsPointless(t *testing.T) {
	for name, failure := range map[string]*http.Response{
		"too many requests":  githubReply(http.StatusTooManyRequests, ""),
		"no request left":    githubReply(http.StatusForbidden, "", "X-RateLimit-Remaining", "0"),
		"secondary limit":    githubReply(http.StatusForbidden, "", "Retry-After", "60"),
		"token not accepted": githubReply(http.StatusUnauthorized, ""),
	} {
		for path, want := range map[string]struct{ jobs, requests int }{
			"/installation/repositories":          {0, 1},
			"/repos/lcp/1/actions/runs":           {0, 2},
			"/repos/lcp/2/actions/runs/2001/jobs": {1, 9}, // one of the three runs is read before
		} {
			github := &githubPages{repos: 3, runs: 1, jobs: 1, failures: map[string]*http.Response{path: failure}}
			a, _ := pagesTestApp(t, github)
			jobs, err := a.listJobsAt(context.Background(), a.Routes["lcp"], firstTurn)
			if err == nil || len(jobs) != want.jobs || len(github.requests) != want.requests {
				t.Errorf("%s for %s: %d jobs, err=%v, requests %v", name, path, len(jobs), err, github.requests)
			}
		}
	}
}

func TestPullReadsEveryPage(t *testing.T) {
	for name, test := range map[string]struct {
		repos, runs, jobs int
		served            map[string]int64
		want              int
	}{
		"jobs of a run":        {repos: 1, runs: 1, jobs: 256, want: 256},
		"exactly one page":     {repos: 1, runs: 1, jobs: 100, want: 100},
		"runs of a repository": {repos: 1, runs: 55, jobs: 1, want: 55},
		"repositories":         {repos: 230, runs: 1, jobs: 1, served: map[string]int64{"lcp/1": 1, "lcp/101": 101, "lcp/230": 230}, want: 3},
	} {
		a, _ := pagesTestApp(t, &githubPages{repos: test.repos, runs: test.runs, jobs: test.jobs})
		r := a.Routes["lcp"]
		if test.served != nil {
			r = route{Repositories: test.served}
		}
		if jobs, err := a.listJobs(context.Background(), r); err != nil || len(jobs) != test.want {
			t.Errorf("%s: read %d jobs, want %d, err=%v", name, len(jobs), test.want, err)
		}
	}
}

func TestSuccessivePullsCoverEverything(t *testing.T) {
	for _, test := range []struct{ repos, runs, minutes int }{
		{41, 1, 2},
		{80, 1, 2},
		{130, 1, 4},
		{1, 61, 2},
		{1, 180, 3},
		// Each half of the repositories has two windows of runs.
		{80, 3, 4},
		{100, 4, 9},
	} {
		github := &githubPages{repos: test.repos, runs: test.runs, jobs: 1}
		a, _ := pagesTestApp(t, github)
		seen := map[int64]bool{}
		for minute := range test.minutes {
			github.requests = nil
			jobs, err := a.listJobsAt(context.Background(), a.Routes["lcp"], firstTurn.Add(time.Duration(minute)*time.Minute))
			if err != nil {
				t.Fatalf("a limit is not a failure: %v", err)
			}
			for _, j := range jobs {
				seen[j.ID] = true
			}
			reads := len(github.jobReads())
			lists := len(github.listedRepositories())
			if lists > pullMaxRepos || reads > pullMaxRuns {
				t.Errorf("%+v: one pull read %d repositories and %d runs", test, lists, reads)
			}
		}
		if want := test.repos * test.runs; len(seen) != want {
			t.Errorf("%+v: %d of %d runs covered", test, len(seen), want)
		}
	}
}

func TestPullReadsADuplicateOnce(t *testing.T) {
	// The last entry of each first page comes again on the second one.
	github := &githubPages{repos: 1, runs: 55, jobs: 150, shift: 1}
	a, _ := pagesTestApp(t, github)
	jobs, err := a.listJobs(context.Background(), a.Routes["lcp"])
	if err != nil || len(jobs) != 55*150 {
		t.Fatalf("read %d jobs, want %d, err=%v", len(jobs), 55*150, err)
	}
	if reads := len(github.jobReads()); reads != 55*2 {
		t.Fatalf("read %d pages of jobs, want two for each run", reads)
	}
}

func TestSlowListKeepsTheRunsAlreadyFound(t *testing.T) {
	for _, test := range []struct {
		name          string
		timeout       time.Duration
		slow          string
		jobs, listed  int
		stoppedWithin time.Duration
	}{
		{"listing out of time", pullTimeout, "/repos/lcp/2/actions/runs", 1, 2, pullListTimeout},
		{"pull out of time", pullListTimeout / 2, "/repos/lcp/2/actions/runs", 0, 2, pullListTimeout / 2},
		{"jobs out of time", pullTimeout, "/repos/lcp/2/actions/runs/2001/jobs", 1, 3, pullTimeout},
	} {
		synctest.Test(t, func(t *testing.T) {
			github := &githubPages{repos: 3, runs: 1, jobs: 1, slow: test.slow}
			a, _ := pagesTestApp(t, github)
			ctx, cancel := context.WithTimeout(context.Background(), test.timeout)
			defer cancel()
			start := time.Now()
			jobs, err := a.listJobsAt(ctx, a.Routes["lcp"], firstTurn)
			if !errors.Is(err, context.DeadlineExceeded) || len(jobs) != test.jobs {
				t.Errorf("%s: read %d jobs, want %d, err=%v", test.name, len(jobs), test.jobs, err)
			}
			if listed := github.listedRepositories(); len(listed) != test.listed {
				t.Errorf("%s: listed the runs of %v, want %d repositories", test.name, listed, test.listed)
			}
			if spent := time.Since(start); spent != test.stoppedWithin {
				t.Errorf("%s: ended after %s, want %s", test.name, spent, test.stoppedWithin)
			}
		})
	}
}

func TestSuccessivePullsStartElsewhere(t *testing.T) {
	github := &githubPages{repos: 3, runs: 2, jobs: 1}
	a, _ := pagesTestApp(t, github)
	var repos, runs []string
	for minute := range 3 {
		github.requests = nil
		if _, err := a.listJobsAt(context.Background(), a.Routes["lcp"], firstTurn.Add(time.Duration(minute)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		repos = append(repos, github.listedRepositories()[0])
		runs = append(runs, github.jobReads()[0])
	}
	if want := []string{"/repos/lcp/1/actions/runs", "/repos/lcp/2/actions/runs", "/repos/lcp/3/actions/runs"}; !slices.Equal(repos, want) {
		t.Errorf("pulls started with the repositories %v, want %v", repos, want)
	}
	if want := []string{"/repos/lcp/1/actions/runs/1001/jobs", "/repos/lcp/1/actions/runs/1002/jobs", "/repos/lcp/2/actions/runs/2001/jobs"}; !slices.Equal(runs, want) {
		t.Errorf("pulls started with the runs %v, want %v", runs, want)
	}
}

func TestWindowCoversEveryCount(t *testing.T) {
	const limit = 12
	for count := range 5*limit + 1 {
		items := make([]int, count)
		for i := range items {
			items[i] = i
		}
		windows := (count + limit - 1) / limit
		// Any turn may come first: here one in the middle of a round.
		seen, first := map[int]bool{}, map[int]bool{}
		for turn := range windows * limit {
			selected, _ := window("items", items, limit, 1001+turn)
			if len(selected) != min(count, limit) {
				t.Fatalf("%d of %d items selected", len(selected), count)
			}
			first[selected[0]] = true
			if turn < windows {
				for _, i := range selected {
					seen[i] = true
				}
			}
		}
		if len(seen) != count || len(first) != count {
			t.Errorf("%d of %d items covered in one round, %d came first", len(seen), count, len(first))
		}
	}
}

func TestListsCutShortStillCoverEverything(t *testing.T) {
	// Each pull has the time to list 10 repositories and to read 5 runs.
	const count, runsEach = 80, 10
	repos := make([]int, count)
	for i := range repos {
		repos[i] = i
	}
	seen := map[int]bool{}
	for minute := range 5000 {
		listed, turn := window("repositories", repos, pullMaxRepos, minute)
		var runs []int
		for _, repo := range listed[:10] {
			for i := range runsEach {
				runs = append(runs, repo*runsEach+i)
			}
		}
		slices.Sort(runs)
		read, _ := window("active runs", runs, pullMaxRuns, turn)
		for _, run := range read[:5] {
			seen[run] = true
		}
	}
	if len(seen) != count*runsEach {
		t.Errorf("%d of %d runs covered", len(seen), count*runsEach)
	}
}
