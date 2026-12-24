package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	sweepEvery        = 120 // seconds between two checks of one App's deliveries
	redeliverPerSweep = 10
	maxDeliveryPages  = 3
	maxDeliveryTries  = 6
)

// retryWork runs every minute. It recovers lost webhooks, re-runs the jobs of
// reclaimed instances and wakes the instance while jobs are waiting.
func (a *app) retryWork(ctx context.Context) error {
	a.redeliverFailed(ctx)
	a.backfillQueued(ctx)
	now := time.Now().Unix()
	reruns, err := a.jobs.due(ctx, pendingRerun, now)
	if err != nil {
		return err
	}
	for _, j := range reruns {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 5*time.Second {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		if err := a.rerun(attempt, j); err != nil {
			log.Printf("re-run of job %d of %s will be retried: %v", j.JobID, j.Repository, err)
		}
		cancel()
	}
	pending, err := a.jobs.due(ctx, pendingLaunch, now)
	if err != nil {
		return err
	}
	wake := false
	for _, j := range pending {
		if now < j.LaunchBy {
			wake = true
			continue
		}
		log.Printf("launch window expired for job %d of %s, it stays queued on GitHub", j.JobID, j.Repository)
		if err := a.jobs.finish(ctx, j.ID, pendingLaunch); err != nil {
			return err
		}
	}
	if !wake {
		return nil
	}
	return a.wakeEC2(ctx)
}

// GitHub does not retry a webhook that got a 429 or a 5xx, for example when
// the Lambda concurrency limit is reached during a burst. Its delivery log
// still lists them, so the controller asks GitHub to send them again.
type delivery struct {
	ID             int64     `json:"id"`
	GUID           string    `json:"guid"`
	DeliveredAt    time.Time `json:"delivered_at"`
	Event          string    `json:"event"`
	Action         string    `json:"action"`
	StatusCode     int       `json:"status_code"`
	InstallationID int64     `json:"installation_id"`
}

// selectRedeliveries returns the newest failed `workflow_job queued` deliveries
// that are still worth sending again. The list is ordered newest first.
func selectRedeliveries(list []delivery, installation int64, now time.Time, limit int) []int64 {
	succeeded := map[string]bool{}
	attempts := map[string]int{}
	for _, d := range list {
		attempts[d.GUID]++
		if d.StatusCode >= 200 && d.StatusCode < 300 {
			succeeded[d.GUID] = true
		}
	}
	var ids []int64
	seen := map[string]bool{}
	for _, d := range list {
		if len(ids) >= limit {
			break
		}
		failed := d.StatusCode == http.StatusTooManyRequests || d.StatusCode >= 500
		if d.Event != "workflow_job" || d.Action != "queued" || !failed || seen[d.GUID] ||
			succeeded[d.GUID] || attempts[d.GUID] >= maxDeliveryTries ||
			now.Sub(d.DeliveredAt) > launchWindow ||
			(installation != 0 && d.InstallationID != 0 && d.InstallationID != installation) {
			continue
		}
		seen[d.GUID] = true
		ids = append(ids, d.ID)
	}
	return ids
}

func (a *app) redeliverFailed(ctx context.Context) {
	for name, r := range a.Routes {
		due, err := a.jobs.claimSweep(ctx, "redeliver-"+name, time.Now().Unix(), sweepEvery)
		if err != nil || !due {
			if err != nil {
				log.Printf("redelivery check for route %s: %v", name, err)
			}
			continue
		}
		step, cancel := context.WithTimeout(ctx, 12*time.Second)
		count, err := a.redeliverRoute(step, r)
		cancel()
		if err != nil {
			log.Printf("redelivery for route %s: %v", name, err)
		} else if count > 0 {
			log.Printf("asked GitHub to send %d missed webhooks again for route %s", count, name)
		}
	}
}

var nextPage = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func (a *app) redeliverRoute(ctx context.Context, r route) (int, error) {
	secret, err := a.readSecret(ctx, r.SecretARN)
	if err != nil {
		return 0, err
	}
	token, err := appJWT(secret)
	if err != nil {
		return 0, err
	}
	var list []delivery
	path := "/app/hook/deliveries?per_page=100"
	for page := 0; page < maxDeliveryPages; page++ {
		var batch []delivery
		header, err := a.githubDo(ctx, http.MethodGet, token, path, nil, &batch, http.StatusOK)
		if err != nil {
			return 0, err
		}
		list = append(list, batch...)
		match := nextPage.FindStringSubmatch(header.Get("Link"))
		if match == nil {
			break
		}
		next, err := url.Parse(match[1])
		if err != nil || next.Query().Get("cursor") == "" {
			break
		}
		path = "/app/hook/deliveries?per_page=100&cursor=" + url.QueryEscape(next.Query().Get("cursor"))
	}
	count := 0
	for _, id := range selectRedeliveries(list, r.InstallationID, time.Now(), redeliverPerSweep) {
		_, err := a.githubDo(ctx, http.MethodPost, token, fmt.Sprintf("/app/hook/deliveries/%d/attempts", id), nil, nil, http.StatusAccepted)
		if err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

type tokenCache struct {
	mu      sync.Mutex
	entries map[string]cachedToken
}

type cachedToken struct {
	value   string
	expires time.Time
}

// githubJobStatus reads the state of a queued job with a read-only
// installation token, cached for the warm life of the Lambda.
func (a *app) githubJobStatus(ctx context.Context, r route, j job) (string, error) {
	if a.jobStatus != nil {
		return a.jobStatus(ctx, r, j)
	}
	token, err := a.actionsToken(ctx, r, "read")
	if err != nil {
		return "", err
	}
	var result struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	owner, repo, _ := strings.Cut(j.Repository, "/")
	path := fmt.Sprintf("/repos/%s/%s/actions/jobs/%d", url.PathEscape(owner), url.PathEscape(repo), j.JobID)
	_, err = a.githubDo(ctx, http.MethodGet, token, path, nil, &result, http.StatusOK)
	var failure *githubError
	if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
		return "gone", nil
	}
	if result.Status == "completed" && result.Conclusion == "cancelled" {
		return "cancelled", err
	}
	return result.Status, err
}

func (a *app) actionsToken(ctx context.Context, r route, access string) (string, error) {
	key := r.SecretARN + "#" + access
	a.tokens.mu.Lock()
	defer a.tokens.mu.Unlock()
	if cached, ok := a.tokens.entries[key]; ok && time.Until(cached.expires) > 5*time.Minute {
		return cached.value, nil
	}
	secret, err := a.readSecret(ctx, r.SecretARN)
	if err != nil {
		return "", err
	}
	appToken, err := appJWT(secret)
	if err != nil {
		return "", err
	}
	var installation struct {
		Token string `json:"token"`
	}
	request := struct {
		Permissions map[string]string `json:"permissions"`
	}{map[string]string{"actions": access}}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", r.InstallationID)
	if err := a.githubPost(ctx, appToken, path, request, &installation); err != nil {
		return "", err
	}
	if installation.Token == "" {
		return "", fmt.Errorf("GitHub installation token missing")
	}
	if a.tokens.entries == nil {
		a.tokens.entries = map[string]cachedToken{}
	}
	a.tokens.entries[key] = cachedToken{installation.Token, time.Now().Add(55 * time.Minute)}
	return installation.Token, nil
}
