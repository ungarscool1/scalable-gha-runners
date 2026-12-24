package main

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

type autoScalingClient interface {
	DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error)
	SetDesiredCapacity(context.Context, *autoscaling.SetDesiredCapacityInput, ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error)
	TerminateInstanceInAutoScalingGroup(context.Context, *autoscaling.TerminateInstanceInAutoScalingGroupInput, ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error)
}

type ec2Pool struct {
	group  string
	client autoScalingClient
}

type ec2Request struct {
	Action     string `json:"action"`
	InstanceID string `json:"instance_id"`
}

var ec2ID = regexp.MustCompile(`^i-[0-9a-f]{17}$`)

func (p ec2Pool) status(ctx context.Context) (types.AutoScalingGroup, error) {
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.group},
	})
	if err != nil {
		return types.AutoScalingGroup{}, err
	}
	if len(out.AutoScalingGroups) != 1 {
		return types.AutoScalingGroup{}, fmt.Errorf("runner ASG %q not found", p.group)
	}
	return out.AutoScalingGroups[0], nil
}

func (a *app) wakeEC2(ctx context.Context) error {
	// Every delivery can acknowledge immediately once one invocation owns
	// this short window. The scheduled scan recovers a failed wake-up.
	due, err := a.jobs.claimSweep(ctx, "wake-ec2-"+a.ec2.group, time.Now().Unix(), 15)
	if err != nil || !due {
		return err
	}
	_, err = a.ec2.client.SetDesiredCapacity(ctx, &autoscaling.SetDesiredCapacityInput{
		AutoScalingGroupName: &a.ec2.group,
		DesiredCapacity:      aws.Int32(1),
	})
	return err
}

func (a *app) nextEC2Job(ctx context.Context) (route, job, error) {
	for name, r := range a.Routes {
		match := func(q queuedJob) bool {
			_, ok := a.matchProfile(r, q.Labels)
			return ok
		}
		jobs, err := a.findQueued(ctx, r, match)
		if err != nil {
			return route{}, job{}, err
		}
		for _, q := range jobs {
			p, ok := a.matchProfile(r, q.Labels)
			if ok {
				return r, job{Route: name, JobID: q.ID, RepoID: q.RepoID, Repository: q.Repository, Profile: p}, nil
			}
		}
	}
	return route{}, job{}, nil
}

func (a *app) reconcileEC2(ctx context.Context) error {
	group, err := a.ec2.status(ctx)
	if err != nil || aws.ToInt32(group.DesiredCapacity) > 0 {
		return err
	}
	_, j, err := a.nextEC2Job(ctx)
	if err != nil || j.JobID == 0 {
		return err
	}
	return a.wakeEC2(ctx)
}

// Only the EC2 instance profile can invoke this separate function. The public
// webhook function never dispatches these requests.
func (a *app) handleEC2Worker(ctx context.Context, request ec2Request) (bootstrapConfig, error) {
	if !ec2ID.MatchString(request.InstanceID) || (request.Action != "next" && request.Action != "drain") {
		return bootstrapConfig{}, fmt.Errorf("invalid EC2 runner request")
	}
	group, err := a.ec2.status(ctx)
	if err != nil {
		return bootstrapConfig{}, err
	}
	for _, instance := range group.Instances {
		if aws.ToString(instance.InstanceId) != request.InstanceID || instance.LifecycleState != types.LifecycleStateInService {
			continue
		}
		r, j, err := a.nextEC2Job(ctx)
		if err != nil {
			return bootstrapConfig{}, err
		}
		if j.JobID != 0 {
			secret, err := a.readSecret(ctx, r.SecretARN)
			if err != nil {
				return bootstrapConfig{}, err
			}
			name := "ec2-" + request.InstanceID + "-" + randomTicket()[:12]
			jit, err := a.githubJIT(ctx, r, secret, j, name)
			return bootstrapConfig{JITConfig: jit}, err
		}
		if request.Action == "drain" {
			// Decrement and terminate the exact caller in one operation. An
			// old retry must never terminate a newly launched instance.
			_, err := a.ec2.client.TerminateInstanceInAutoScalingGroup(ctx, &autoscaling.TerminateInstanceInAutoScalingGroupInput{
				InstanceId:                     &request.InstanceID,
				ShouldDecrementDesiredCapacity: aws.Bool(true),
			})
			if err != nil {
				return bootstrapConfig{}, err
			}
			return bootstrapConfig{Draining: true}, nil
		}
		return bootstrapConfig{}, nil
	}
	return bootstrapConfig{}, fmt.Errorf("instance is not in service in the runner ASG")
}
