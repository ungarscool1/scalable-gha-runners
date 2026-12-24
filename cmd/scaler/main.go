package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

// A route is one GitHub App installation, with its own webhook path.
type route struct {
	Repositories   map[string]int64 `json:"repositories"`
	Owners         []string         `json:"owners"`
	InstallationID int64            `json:"installation_id"`
	RunnerGroupID  int64            `json:"runner_group_id"`
	SecretARN      string           `json:"secret_arn"`
	Profiles       []string         `json:"profiles"`
	DefaultProfile string           `json:"default_profile"`
}

// allows reports whether the route accepts a repository, either through an
// explicit name and ID pair or through its owner account.
func (r route) allows(repository string, id int64) bool {
	if id <= 0 {
		return false
	}
	if want, ok := r.Repositories[repository]; ok {
		return want == id
	}
	owner, _, _ := strings.Cut(repository, "/")
	return slices.Contains(r.Owners, owner)
}

// A profile is one runs-on label and the runner image it selects.
type profile struct {
	Name   string   `json:"-"`
	Labels []string `json:"labels"`
	Image  string   `json:"image"`
}

type configuration struct {
	Routes   map[string]route   `json:"routes"`
	Profiles map[string]profile `json:"profiles"`
}

type app struct {
	configuration
	jobs    jobStore
	ec2     ec2Pool
	secrets secretReader
	http    *http.Client

	// jobStatus overrides the GitHub lookup in tests.
	jobStatus func(context.Context, route, job) (string, error)
	tokens    tokenCache
	// queuedJobs overrides the GitHub listing of queued jobs in tests.
	queuedJobs func(context.Context, route) ([]queuedJob, error)
}

type secretReader interface {
	GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

func main() {
	var settings configuration
	if err := json.Unmarshal([]byte(os.Getenv("SCALER_CONFIG")), &settings); err != nil {
		log.Fatal("invalid SCALER_CONFIG")
	}
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	server := &app{
		configuration: settings,
		jobs:          dynamoStore{client: dynamodb.NewFromConfig(cfg), table: os.Getenv("JOB_TABLE")},
		ec2:           ec2Pool{group: os.Getenv("EC2_RUNNER_GROUP"), client: autoscaling.NewFromConfig(cfg)},
		secrets:       secretsmanager.NewFromConfig(cfg),
		http: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if os.Getenv("EC2_RUNNER_WORKER") == "true" {
		lambda.Start(server.handleEC2Worker)
		return
	}
	lambda.Start(server.handle)
}

func (a *app) handle(ctx context.Context, payload json.RawMessage) (events.LambdaFunctionURLResponse, error) {
	var event struct {
		Source     string `json:"source"`
		DetailType string `json:"detail-type"`
		Detail     struct {
			InstanceID string `json:"instance-id"`
		} `json:"detail"`
		events.LambdaFunctionURLRequest
	}
	if err := json.Unmarshal(payload, &event); err != nil {
		return response(400), nil
	}
	if event.Source == "aws.events" && event.DetailType == "Scheduled Event" && event.RequestContext.HTTP.Method == "" {
		return response(204), a.retryWork(ctx)
	}
	if event.Source == "aws.ec2" && event.DetailType == "EC2 Spot Instance Interruption Warning" && event.RequestContext.HTTP.Method == "" {
		return response(204), a.jobs.recordInterruption(ctx, event.Detail.InstanceID, time.Now().Unix())
	}
	if event.RequestContext.HTTP.Method != http.MethodPost {
		return response(405), nil
	}
	name, found := strings.CutPrefix(event.RawPath, "/webhooks/")
	if !found {
		return response(404), nil
	}
	return a.webhook(ctx, name, event.LambdaFunctionURLRequest), nil
}

func response(status int) events.LambdaFunctionURLResponse {
	return events.LambdaFunctionURLResponse{
		StatusCode: status,
		Headers:    map[string]string{"cache-control": "no-store"},
	}
}

func failed(operation string, err error) events.LambdaFunctionURLResponse {
	log.Printf("%s: %v", operation, err)
	return response(503)
}

func (a *app) readSecret(ctx context.Context, arn string) (credentials, error) {
	out, err := a.secrets.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &arn})
	if err != nil {
		return credentials{}, fmt.Errorf("read route secret: %w", err)
	}
	var secret credentials
	if out.SecretString == nil || json.Unmarshal([]byte(*out.SecretString), &secret) != nil || secret.WebhookSecret == "" {
		return credentials{}, fmt.Errorf("invalid route secret")
	}
	return secret, nil
}
