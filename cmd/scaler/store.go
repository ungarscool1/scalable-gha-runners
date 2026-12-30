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

// GitHub cancels a job that waits for a day, and an interruption is remembered
// for as long, so no item is useful after that.
const retention = 24 * time.Hour

// leaseSeconds keeps a request from being handed out twice in a row.
const leaseSeconds = 30

type job struct {
	ID          string `dynamodbav:"id"`
	Route       string `dynamodbav:"route"`
	RepoID      int64  `dynamodbav:"repository_id"`
	Repository  string `dynamodbav:"repository"`
	Profile     string `dynamodbav:"profile,omitempty"`
	Pending     string `dynamodbav:"pending"`
	NextAttempt int64  `dynamodbav:"next_attempt"`
	RerunBy     int64  `dynamodbav:"rerun_by,omitempty"`
	Failures    int64  `dynamodbav:"failures,omitempty"` // launches that failed
	RetryAt     int64  `dynamodbav:"retry_at,omitempty"` // end of the wait after the last one
	Expires     int64  `dynamodbav:"expires_at"`
	JobID       int64  `dynamodbav:"job_id"`
	RunID       int64  `dynamodbav:"run_id,omitempty"`
	Attempt     int64  `dynamodbav:"attempt,omitempty"`
}

type jobStore interface {
	create(context.Context, job) (bool, error)
	lease(context.Context, job, int64) (bool, error)
	reserve(context.Context, string, int64) error
	drop(context.Context, string) error
	finishRerun(context.Context, string) error
	due(context.Context, string, int64) ([]job, error)
	waiting(context.Context) (map[int64]job, error)
	find(context.Context, string) (job, bool, error)
	postpone(context.Context, job) error
	recordInterruption(context.Context, string, int64) error
	interrupted(context.Context, string) (bool, error)
	watch(context.Context, string, int64) (instance, error)
	recordCall(context.Context, string, int64, bool) (bool, error)
	retire(context.Context, string, int64) (bool, error)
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
			":next":  number(now + leaseSeconds),
		},
	})
	return conditional(err)
}

// reserve keeps a leased request from other instances until the given time.
func (s dynamoStore) reserve(ctx context.Context, id string, until int64) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(id),
		ConditionExpression:       aws.String("pending = :phase"),
		UpdateExpression:          aws.String("SET next_attempt = :until"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":phase": stringValue(pendingLaunch), ":until": number(until)},
	})
	_, err = conditional(err)
	return err
}

// drop deletes the request of a job that no longer needs a runner.
func (s dynamoStore) drop(ctx context.Context, id string) error {
	_, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.table, Key: jobKey(id)})
	return err
}

// finishRerun keeps the item until it expires: while the workflow run is
// active, the pull still sees the lost job and would plan the re-run again.
func (s dynamoStore) finishRerun(ctx context.Context, id string) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(id),
		ConditionExpression:       aws.String("pending = :phase"),
		UpdateExpression:          aws.String("REMOVE pending, next_attempt"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":phase": stringValue(pendingRerun)},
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

// waiting returns the requests of all jobs that wait for an instance, by
// GitHub job ID.
func (s dynamoStore) waiting(ctx context.Context) (map[int64]job, error) {
	requests := map[int64]job{}
	pages := dynamodb.NewQueryPaginator(s.client, &dynamodb.QueryInput{
		TableName:                 &s.table,
		IndexName:                 aws.String("pending-work"),
		KeyConditionExpression:    aws.String("pending = :phase"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":phase": stringValue(pendingLaunch)},
	})
	for pages.HasMorePages() {
		out, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		var jobs []job
		if err := attributevalue.UnmarshalListOfMaps(out.Items, &jobs); err != nil {
			return nil, err
		}
		for _, j := range jobs {
			requests[j.JobID] = j
		}
	}
	return requests, nil
}

func (s dynamoStore) find(ctx context.Context, id string) (job, bool, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &s.table,
		ConsistentRead: aws.Bool(true),
		Key:            jobKey(id),
	})
	if err != nil || out.Item == nil {
		return job{}, false, err
	}
	var j job
	err = attributevalue.UnmarshalMap(out.Item, &j)
	return j, err == nil, err
}

// postpone saves the failures of a request and delays it. The condition
// keeps it from creating again a request that was dropped in the meantime.
func (s dynamoStore) postpone(ctx context.Context, j job) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(j.ID),
		ConditionExpression: aws.String("pending = :phase"),
		UpdateExpression:    aws.String("SET failures = :failures, retry_at = :retry, next_attempt = :retry"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase":    stringValue(pendingLaunch),
			":failures": number(j.Failures),
			":retry":    number(j.RetryAt),
		},
	})
	_, err = conditional(err)
	return err
}

// recordInterruption remembers that AWS reclaims a Spot instance.
func (s dynamoStore) recordInterruption(ctx context.Context, instanceID string, now int64) error {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(interruptionKey(instanceID)),
		UpdateExpression:          aws.String("SET expires_at = :expires"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":expires": number(now + int64(retention/time.Second))},
	})
	return err
}

func (s dynamoStore) interrupted(ctx context.Context, instanceID string) (bool, error) {
	out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &s.table,
		ConsistentRead: aws.Bool(true),
		Key:            jobKey(interruptionKey(instanceID)),
	})
	return err == nil && out.Item != nil, err
}

// watch returns what is known of an instance in service and remembers when it
// was first seen. The scaler calls it every minute, which also keeps the item
// from expiring during a job of several days: without the item, the busy
// instance would look like one that never called.
func (s dynamoStore) watch(ctx context.Context, instanceID string, now int64) (instance, error) {
	out, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        &s.table,
		Key:              jobKey(instanceKey(instanceID)),
		UpdateExpression: aws.String("SET first_seen = if_not_exists(first_seen, :now), expires_at = :expires"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":now":     number(now),
			":expires": number(now + int64(retention/time.Second)),
		},
		ReturnValues: types.ReturnValueAllNew,
	})
	if err != nil {
		return instance{}, err
	}
	var i instance
	err = attributevalue.UnmarshalMap(out.Attributes, &i)
	return i, err
}

// recordCall is refused once the scaler has retired the instance. It is also
// refused after a newer call: a delayed one must not mark as idle an instance
// that has received a job since.
func (s dynamoStore) recordCall(ctx context.Context, instanceID string, now int64, busy bool) (bool, error) {
	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &s.table,
		Key:                 jobKey(instanceKey(instanceID)),
		ConditionExpression: aws.String("attribute_not_exists(retired) AND (attribute_not_exists(last_call) OR last_call <= :now)"),
		UpdateExpression:    aws.String("SET last_call = :now, busy = :busy, expires_at = :expires"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":now":     number(now),
			":busy":    &types.AttributeValueMemberBOOL{Value: busy},
			":expires": number(now + int64(retention/time.Second)),
		},
	})
	return conditional(err)
}

// retire marks an instance that is about to be terminated, unless it has called
// since lastCall, which is 0 if it never called.
func (s dynamoStore) retire(ctx context.Context, instanceID string, lastCall int64) (bool, error) {
	input := &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       jobKey(instanceKey(instanceID)),
		ConditionExpression:       aws.String("attribute_not_exists(last_call)"),
		UpdateExpression:          aws.String("SET retired = :true"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":true": &types.AttributeValueMemberBOOL{Value: true}},
	}
	if lastCall != 0 {
		input.ConditionExpression = aws.String("last_call = :last")
		input.ExpressionAttributeValues[":last"] = number(lastCall)
	}
	_, err := s.client.UpdateItem(ctx, input)
	return conditional(err)
}
