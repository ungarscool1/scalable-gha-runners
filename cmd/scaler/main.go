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

// A route is one GitHub App installation.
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

// handle serves the two EventBridge rules: the pull of every minute and the
// notice that AWS reclaims a Spot instance.
func (a *app) handle(ctx context.Context, event events.CloudWatchEvent) error {
	switch event.DetailType {
	case "Scheduled Event":
		// No error is returned: the next minute is the retry.
		if err := a.replaceSilentInstances(ctx); err != nil {
			log.Printf("check of the instances: %v", err)
		}
		if err := a.pull(ctx); err != nil {
			log.Printf("pull: %v", err)
		}
		if err := a.runReruns(ctx); err != nil {
			log.Printf("re-runs: %v", err)
		}
		return nil
	case "EC2 Spot Instance Interruption Warning":
		var detail struct {
			InstanceID string `json:"instance-id"`
		}
		if err := json.Unmarshal(event.Detail, &detail); err != nil {
			return err
		}
		log.Printf("AWS reclaims the Spot instance %s in two minutes", detail.InstanceID)
		if err := a.jobs.recordInterruption(ctx, detail.InstanceID, time.Now().Unix()); err != nil {
			return err
		}
		// The job is still running, so this pull can find it.
		return a.pull(ctx)
	}
	return fmt.Errorf("unexpected event %q", event.DetailType)
}

func (a *app) readSecret(ctx context.Context, arn string) (credentials, error) {
	out, err := a.secrets.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &arn})
	if err != nil {
		return credentials{}, fmt.Errorf("read route secret: %w", err)
	}
	var secret credentials
	if out.SecretString == nil || json.Unmarshal([]byte(*out.SecretString), &secret) != nil {
		return credentials{}, fmt.Errorf("invalid route secret")
	}
	return secret, nil
}
