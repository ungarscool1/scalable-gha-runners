package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type job struct {
	ID          string  `dynamodbav:"id"`
	Route       string  `dynamodbav:"route"`
	RepoID      int64   `dynamodbav:"repository_id"`
	Repository  string  `dynamodbav:"repository"`
	Profile     profile `dynamodbav:"profile"`
	CallbackURL string  `dynamodbav:"callback_url"`
	MicroVMID   string  `dynamodbav:"microvm_id,omitempty"`
	Terminated  bool    `dynamodbav:"terminated,omitempty"`
	ClientToken string  `dynamodbav:"client_token"`
	Ticket      string  `dynamodbav:"ticket"`
	Pending     string  `dynamodbav:"pending"`
	NextAttempt int64   `dynamodbav:"next_attempt"`
	LaunchBy    int64   `dynamodbav:"launch_by"`
	Expires     int64   `dynamodbav:"expires_at"`
	Claimed     bool    `dynamodbav:"claimed,omitempty"`
	JobID       int64   `dynamodbav:"job_id,omitempty"`
	RunID       int64   `dynamodbav:"run_id,omitempty"`
	Attempt     int64   `dynamodbav:"attempt,omitempty"`
	Slot        string  `dynamodbav:"slot,omitempty"`
	SlotUntil   int64   `dynamodbav:"slot_until,omitempty"`
	LaunchedAt  int64   `dynamodbav:"launched_at,omitempty"`
}

type jobStore interface {
	create(context.Context, job) (bool, error)
	lease(context.Context, job, int64) (bool, error)
	recordVM(context.Context, string, string) error
	queueStop(context.Context, string, int64) (bool, error)
	finish(context.Context, string, string) error
	due(context.Context, string, int64) ([]job, error)
	get(context.Context, string) (job, error)
	claim(context.Context, string, string, int64) (bool, error)
	acquireSlot(context.Context, job, int64) (bool, error)
	releaseSlot(context.Context, string) error
	expiredSlots(context.Context, int64) ([]job, error)
	claimSweep(context.Context, string, int64, int64) (bool, error)
	runnerCapacity(context.Context, string, int64) (int, error)
	rememberCallback(context.Context, string) error
	callback(context.Context) (string, error)
	recordInterruption(context.Context, string, int64) error
}

type dynamoStore struct {
	client *dynamodb.Client
	table  string
}

func (s dynamoStore) create(ctx context.Context, j job) (bool, error) {
	item, err := attributevalue.MarshalMap(j)
	if err != nil {
		return false, err
	}
	_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           &s.table,
		Item:                item,
		ConditionExpression: aws.String("attribute_not_exists(id)"),
	})
	return conditional(err)
}

func (s dynamoStore) lease(ctx context.Context, j job, now int64) (bool, error) {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(j.ID),
		ConditionExpression: aws.String("pending = :phase AND next_attempt <= :now"),
		UpdateExpression:    aws.String("SET next_attempt = :next"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase": stringValue(j.Pending),
			":now":   number(now),
			":next":  number(now + 30),
		},
	})
	return conditional(err)
}

func (s dynamoStore) recordVM(ctx context.Context, id, microVMID string) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(id),
		ConditionExpression: aws.String("pending = :phase"),
		UpdateExpression:    aws.String("SET microvm_id = :microvm, launched_at = :now REMOVE pending, next_attempt"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase":   stringValue(pendingLaunch),
			":microvm": stringValue(microVMID),
			":now":     number(time.Now().Unix()),
		},
	})
	_, err = conditional(err)
	return err
}

func (s dynamoStore) queueStop(ctx context.Context, id string, now int64) (bool, error) {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(id),
		ConditionExpression: aws.String("attribute_exists(microvm_id) AND attribute_not_exists(#terminated) AND attribute_not_exists(pending)"),
		UpdateExpression:    aws.String("SET pending = :phase, next_attempt = :now"),
		ExpressionAttributeNames: map[string]string{
			"#terminated": "terminated",
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase": stringValue(pendingStop),
			":now":   number(now),
		},
	})
	return conditional(err)
}

func (s dynamoStore) finish(ctx context.Context, id, phase string) error {
	update := "REMOVE pending, next_attempt"
	values := map[string]types.AttributeValue{":phase": stringValue(phase)}
	var names map[string]string
	if phase == pendingStop {
		update = "SET #terminated = :yes " + update
		names = map[string]string{"#terminated": "terminated"}
		values[":yes"] = &types.AttributeValueMemberBOOL{Value: true}
	}
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(id),
		ConditionExpression:       aws.String("pending = :phase"),
		UpdateExpression:          &update,
		ExpressionAttributeNames:  names,
		ExpressionAttributeValues: values,
	})
	_, err = conditional(err)
	return err
}

func (s dynamoStore) due(ctx context.Context, phase string, now int64) ([]job, error) {
	out, err := s.client.Query(ctx, &dynamodb.QueryInput{
		TableName:              &s.table,
		IndexName:              aws.String("pending-work"),
		Limit:                  aws.Int32(50),
		KeyConditionExpression: aws.String("pending = :phase AND next_attempt <= :now"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase": stringValue(phase),
			":now":   number(now),
		},
	})
	if err != nil {
		return nil, err
	}
	var jobs []job
	err = attributevalue.UnmarshalListOfMaps(out.Items, &jobs)
	return jobs, err
}

func (s dynamoStore) get(ctx context.Context, id string) (job, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &s.table,
		ConsistentRead: aws.Bool(true),
		Key:            jobKey(id),
	})
	if err != nil {
		return job{}, err
	}
	var j job
	err = attributevalue.UnmarshalMap(out.Item, &j)
	return j, err
}

func (s dynamoStore) claim(ctx context.Context, id, ticket string, now int64) (bool, error) {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(id),
		ConditionExpression: aws.String("ticket = :ticket AND attribute_not_exists(claimed) AND launch_by > :now"),
		UpdateExpression:    aws.String("SET claimed = :yes"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":ticket": &types.AttributeValueMemberS{Value: ticket},
			":now":    number(now),
			":yes":    &types.AttributeValueMemberBOOL{Value: true},
		},
	})
	return conditional(err)
}

// claimSweep lets one Lambda invocation per interval run a periodic task. The
// item has no `pending` attribute, so the retry index never lists it.
func (s dynamoStore) claimSweep(ctx context.Context, name string, now, every int64) (bool, error) {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                &s.table,
		Key:                      jobKey("sweep#" + name),
		ConditionExpression:      aws.String("attribute_not_exists(#next) OR #next <= :now"),
		UpdateExpression:         aws.String("SET #next = :later"),
		ExpressionAttributeNames: map[string]string{"#next": "sweep_at"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":now":   number(now),
			":later": number(now + every),
		},
	})
	return conditional(err)
}

// A profile's running VMs are counted in a separate item of the same table.
// The job and the counter change in one transaction, so a retried launch or
// stop never counts twice.
func slotKey(profile string) map[string]types.AttributeValue {
	return jobKey("slots#" + profile)
}

func (s dynamoStore) acquireSlot(ctx context.Context, j job, now int64) (bool, error) {
	until := now + int64(j.Profile.MaximumSeconds) + 300
	_, err := s.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{
			TableName:                &s.table,
			Key:                      jobKey(j.ID),
			ConditionExpression:      aws.String("attribute_not_exists(#slot)"),
			UpdateExpression:         aws.String("SET #slot = :slot, #until = :until"),
			ExpressionAttributeNames: map[string]string{"#slot": "slot", "#until": "slot_until"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":slot":  stringValue(j.Profile.Name),
				":until": number(until),
			},
		}},
		{Update: &types.Update{
			TableName:                &s.table,
			Key:                      slotKey(j.Profile.Name),
			ConditionExpression:      aws.String("attribute_not_exists(#active) OR #active < :max"),
			UpdateExpression:         aws.String("ADD #active :one"),
			ExpressionAttributeNames: map[string]string{"#active": "active"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":max": number(int64(j.Profile.MaxConcurrent)),
				":one": number(1),
			},
		}},
	}})
	if err == nil {
		return true, nil
	}
	var cancelled *types.TransactionCanceledException
	if errors.As(err, &cancelled) && len(cancelled.CancellationReasons) == 2 {
		failed := func(i int) bool {
			return aws.ToString(cancelled.CancellationReasons[i].Code) == "ConditionalCheckFailed"
		}
		if failed(0) {
			return true, nil // this job already holds its slot
		}
		if failed(1) {
			return false, nil // at capacity
		}
	}
	return false, err
}

func (s dynamoStore) releaseSlot(ctx context.Context, id string) error {
	j, err := s.get(ctx, id)
	if err != nil || j.Slot == "" {
		return err
	}
	_, err = s.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{
			TableName:                &s.table,
			Key:                      jobKey(id),
			ConditionExpression:      aws.String("#slot = :slot"),
			UpdateExpression:         aws.String("REMOVE #slot, #until"),
			ExpressionAttributeNames: map[string]string{"#slot": "slot", "#until": "slot_until"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":slot": stringValue(j.Slot),
			},
		}},
		{Update: &types.Update{
			TableName:                &s.table,
			Key:                      slotKey(j.Slot),
			UpdateExpression:         aws.String("ADD #active :minus"),
			ExpressionAttributeNames: map[string]string{"#active": "active"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":minus": number(-1),
			},
		}},
	}})
	var cancelled *types.TransactionCanceledException
	if errors.As(err, &cancelled) {
		return nil // another call released it first
	}
	return err
}

// expiredSlots returns jobs whose VM must be gone by now but never released
// its slot, for example after a crash that skipped the completion call.
func (s dynamoStore) expiredSlots(ctx context.Context, now int64) ([]job, error) {
	var jobs []job
	var start map[string]types.AttributeValue
	for {
		out, err := s.client.Scan(ctx, &dynamodb.ScanInput{
			TableName:                &s.table,
			FilterExpression:         aws.String("attribute_exists(#slot) AND #until < :now"),
			ExpressionAttributeNames: map[string]string{"#slot": "slot", "#until": "slot_until"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":now": number(now),
			},
			ExclusiveStartKey: start,
		})
		if err != nil {
			return nil, err
		}
		var page []job
		if err := attributevalue.UnmarshalListOfMaps(out.Items, &page); err != nil {
			return nil, err
		}
		jobs = append(jobs, page...)
		if start = out.LastEvaluatedKey; start == nil {
			return jobs, nil
		}
	}
}

func jobKey(id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: id}}
}

func stringValue(value string) types.AttributeValue {
	return &types.AttributeValueMemberS{Value: value}
}

func number(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(n, 10)}
}

func conditional(err error) (bool, error) {
	var rejected *types.ConditionalCheckFailedException
	if errors.As(err, &rejected) {
		return false, nil
	}
	return err == nil, err
}

// runnerCapacity counts the runners of a route that can still pick up a
// queued job: launches waiting for capacity, and VMs started less than
// three minutes ago, which is longer than a VM waits for a job.
func (s dynamoStore) runnerCapacity(ctx context.Context, route string, now int64) (int, error) {
	count := 0
	var start map[string]types.AttributeValue
	for {
		out, err := s.client.Scan(ctx, &dynamodb.ScanInput{
			TableName:        &s.table,
			FilterExpression: aws.String("#route = :route AND (#pending = :launch OR (attribute_exists(microvm_id) AND attribute_not_exists(#terminated) AND launched_at > :recent))"),
			ExpressionAttributeNames: map[string]string{
				"#route": "route", "#pending": "pending", "#terminated": "terminated",
			},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":route":  stringValue(route),
				":launch": stringValue(pendingLaunch),
				":recent": number(now - 180),
			},
			Select:            types.SelectCount,
			ExclusiveStartKey: start,
		})
		if err != nil {
			return 0, err
		}
		count += int(out.Count)
		if start = out.LastEvaluatedKey; start == nil {
			return count, nil
		}
	}
}

// recordInterruption remembers for a day that AWS reclaims a Spot instance.
func (s dynamoStore) recordInterruption(ctx context.Context, instanceID string, now int64) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(interruptionKey(instanceID)),
		UpdateExpression:          aws.String("SET expires_at = :expires"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":expires": number(now + 24*3600)},
	})
	return err
}

// The scheduled run has no HTTP request, so the webhook leaves its own
// address in the table for the backfill to use.
func (s dynamoStore) rememberCallback(ctx context.Context, url string) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey("config#callback"),
		UpdateExpression:          aws.String("SET callback_url = :url"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":url": stringValue(url)},
	})
	return err
}

func (s dynamoStore) callback(ctx context.Context) (string, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: jobKey("config#callback"), ConsistentRead: aws.Bool(true)})
	if err != nil || out.Item == nil {
		return "", err
	}
	var item struct {
		URL string `dynamodbav:"callback_url"`
	}
	err = attributevalue.UnmarshalMap(out.Item, &item)
	return item.URL, err
}
