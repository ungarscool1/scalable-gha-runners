package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type credentials struct {
	WebhookSecret string `json:"webhook_secret"`
	AppID         int64  `json:"app_id"`
	PrivateKey    string `json:"private_key_pem"`
}

func (a *app) githubJIT(ctx context.Context, r route, secret credentials, j job, name string) (string, error) {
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

	owner, repo, _ := strings.Cut(j.Repository, "/")
	path = "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions/runners/generate-jitconfig"
	var result struct {
		Config string `json:"encoded_jit_config"`
	}
	jitRequest := struct {
		Name   string   `json:"name"`
		Group  int64    `json:"runner_group_id"`
		Labels []string `json:"labels"`
	}{name, r.RunnerGroupID, j.Profile.Labels}
	if err := a.githubPost(ctx, installation.Token, path, jitRequest, &result); err != nil {
		return "", err
	}
	if result.Config == "" {
		return "", fmt.Errorf("GitHub JIT configuration missing")
	}
	return result.Config, nil
}

func (a *app) githubPost(ctx context.Context, token, path string, input, output any) error {
	_, err := a.githubDo(ctx, http.MethodPost, token, path, input, output, http.StatusCreated)
	return err
}

// githubDo calls the GitHub API and returns the response headers. The status
// is part of the error so callers can tell a missing resource from an outage.
func (a *app) githubDo(ctx context.Context, method, token, path string, input, output any, want int) (http.Header, error) {
	var payload io.Reader
	if input != nil {
		body, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		return nil, &githubError{Status: res.StatusCode, Path: path}
	}
	if output == nil {
		return res.Header, nil
	}
	return res.Header, json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(output)
}

type githubError struct {
	Status int
	Path   string
}

func (e *githubError) Error() string {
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
