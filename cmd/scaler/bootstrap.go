package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/golang-jwt/jwt/v5"

	"github.com/ungarscool1/scalable-gha-runners/internal/runnerapi"
)

type credentials struct {
	WebhookSecret string `json:"webhook_secret"`
	AppID         int64  `json:"app_id"`
	PrivateKey    string `json:"private_key_pem"`
	GiteaToken    string `json:"registration_token"`
}

type bootstrapConfig struct {
	JITConfig   string   `json:"jit_config,omitempty"`
	InstanceURL string   `json:"instance_url,omitempty"`
	Token       string   `json:"token,omitempty"`
	Name        string   `json:"name,omitempty"`
	Labels      []string `json:"labels,omitempty"`
}

func (a *app) bootstrap(ctx context.Context, req events.LambdaFunctionURLRequest) events.LambdaFunctionURLResponse {
	var input runnerapi.Ticket
	body, valid := requestBody(req, 1024)
	if !valid || json.Unmarshal(body, &input) != nil || !code.MatchString(input.Job) || !code.MatchString(input.Value) {
		return response(400)
	}
	j, err := a.jobs.get(ctx, input.Job)
	if err != nil {
		return failed("read launch request", err)
	}
	r, allowed := a.Routes[j.Route]
	if !allowed || r.Provider != j.Profile.Provider || r.Repositories[j.Repository] != j.RepoID || j.Claimed || j.LaunchBy <= time.Now().Unix() || !hmac.Equal([]byte(j.Ticket), []byte(input.Value)) {
		return response(403)
	}
	secret, err := a.readSecret(ctx, r.SecretARN)
	if err != nil {
		return failed("bootstrap secret", err)
	}
	claimed, err := a.jobs.claim(ctx, j.ID, input.Value, time.Now().Unix())
	if err != nil {
		return failed("claim bootstrap ticket", err)
	}
	if !claimed {
		return response(403)
	}
	runnerName := "microvm-" + j.ID[:24]
	var cfg bootstrapConfig
	switch r.Provider {
	case "github":
		cfg.JITConfig, err = a.githubJIT(ctx, r, secret, j, runnerName)
	case "gitea":
		if secret.GiteaToken == "" {
			err = fmt.Errorf("missing Gitea registration token")
		}
		cfg = bootstrapConfig{
			InstanceURL: r.InstanceURL,
			Token:       secret.GiteaToken,
			Name:        runnerName,
			Labels:      j.Profile.Labels,
		}
	default:
		err = fmt.Errorf("unknown provider")
	}
	if err != nil {
		return failed("issue runner configuration", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return failed("encode runner configuration", err)
	}
	result := response(200)
	result.Headers["content-type"] = "application/json"
	result.Body = string(raw)
	return result
}

func (a *app) githubJIT(ctx context.Context, r route, secret credentials, j job, name string) (string, error) {
	if secret.AppID <= 0 {
		return "", fmt.Errorf("missing GitHub App ID")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(secret.PrivateKey))
	if err != nil {
		return "", fmt.Errorf("invalid GitHub App private key")
	}
	now := time.Now()
	appToken, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(secret.AppID, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-30 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).SignedString(key)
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
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return fmt.Errorf("GitHub returned HTTP %d for %s", res.StatusCode, path)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(output)
}
