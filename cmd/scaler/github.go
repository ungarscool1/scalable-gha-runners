package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type credentials struct {
	AppID      int64  `json:"app_id"`
	PrivateKey string `json:"private_key_pem"`
}

func (a *app) githubJIT(ctx context.Context, r route, secret credentials, j job, labels []string, name string) (string, error) {
	appToken, err := appJWT(secret)
	if err != nil {
		return "", err
	}

	var installation struct {
		Token string `json:"token"`
	}
	tokenRequest := struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}{[]int64{j.RepoID}, map[string]string{"administration": "write"}}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", r.InstallationID)
	if err := a.githubPost(ctx, appToken, path, tokenRequest, &installation); err != nil {
		return "", err
	}
	if installation.Token == "" {
		return "", fmt.Errorf("GitHub installation token missing")
	}

	path = actionsPath(j.Repository) + "/runners/generate-jitconfig"
	var result struct {
		Config string `json:"encoded_jit_config"`
	}
	jitRequest := struct {
		Name   string   `json:"name"`
		Group  int64    `json:"runner_group_id"`
		Labels []string `json:"labels"`
	}{name, r.RunnerGroupID, labels}
	if err := a.githubPost(ctx, installation.Token, path, jitRequest, &result); err != nil {
		return "", err
	}
	if result.Config == "" {
		return "", fmt.Errorf("GitHub JIT configuration missing")
	}
	return result.Config, nil
}

func (a *app) githubPost(ctx context.Context, token, path string, input, output any) error {
	return a.githubDo(ctx, http.MethodPost, token, path, input, output, http.StatusCreated)
}

func (a *app) githubGet(ctx context.Context, token, path string, output any) error {
	return a.githubDo(ctx, http.MethodGet, token, path, nil, output, http.StatusOK)
}

func actionsPath(repository string) string {
	owner, repo, _ := strings.Cut(repository, "/")
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions"
}

// githubDo calls the GitHub API. The status is part of the error so callers can tell a missing resource from an outage.
func (a *app) githubDo(ctx context.Context, method, token, path string, input, output any, want int) error {
	var payload io.Reader
	if input != nil {
		body, err := json.Marshal(input)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		return &githubError{Status: res.StatusCode, Path: path, RateLimited: rateLimited(res)}
	}
	if output == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(output)
}

type githubError struct {
	Status      int
	Path        string
	RateLimited bool
}

// rateLimited tells a rate limit from a missing permission: GitHub may answer 403 for both.
func rateLimited(res *http.Response) bool {
	return res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusForbidden &&
		(res.Header.Get("X-RateLimit-Remaining") == "0" || res.Header.Get("Retry-After") != "")
}

func (e *githubError) Error() string {
	if e.RateLimited {
		return fmt.Sprintf("GitHub rate limit reached: HTTP %d for %s", e.Status, e.Path)
	}
	return fmt.Sprintf("GitHub returned HTTP %d for %s", e.Status, e.Path)
}

// appJWT signs the short-lived token that authenticates as the GitHub App.
func appJWT(secret credentials) (string, error) {
	if secret.AppID <= 0 {
		return "", fmt.Errorf("missing GitHub App ID")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(secret.PrivateKey))
	if err != nil {
		return "", fmt.Errorf("invalid GitHub App private key")
	}
	now := time.Now()
	return jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(secret.AppID, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-30 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).SignedString(key)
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
	err = a.githubGet(ctx, token, fmt.Sprintf("%s/jobs/%d", actionsPath(j.Repository), j.JobID), &result)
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
