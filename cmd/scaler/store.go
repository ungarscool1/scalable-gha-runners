package main

import (
	"context"
	"errors"
	"strconv"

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
		UpdateExpression:    aws.String("SET microvm_id = :microvm REMOVE pending, next_attempt"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":phase":   stringValue(pendingLaunch),
			":microvm": stringValue(microVMID),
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
