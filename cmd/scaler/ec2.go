package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

// The EC2 backend keeps the webhook, queue and backfill of the MicroVM one but
// replaces RunMicrovm: the controller wakes an Auto Scaling group, and its
// instance asks a second Lambda for jobs until the queue stays empty.
//
// A launch request stays pending until GitHub no longer reports its job as
// queued. A runner takes any matching job of its repository, so this is the
// only reliable sign that the request has been served.
type ec2Pool struct {
	group  string
	client autoScalingClient
}

type autoScalingClient interface {
	DescribeAutoScalingGroups(context.Context, *autoscaling.DescribeAutoScalingGroupsInput, ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error)
	SetDesiredCapacity(context.Context, *autoscaling.SetDesiredCapacityInput, ...func(*autoscaling.Options)) (*autoscaling.SetDesiredCapacityOutput, error)
	TerminateInstanceInAutoScalingGroup(context.Context, *autoscaling.TerminateInstanceInAutoScalingGroupInput, ...func(*autoscaling.Options)) (*autoscaling.TerminateInstanceInAutoScalingGroupOutput, error)
}

const (
	ec2Next  = "next"  // ask for a job
	ec2Drain = "drain" // ask for a job, or terminate the instance if there is none

	wakeEvery = 15 // seconds between two wake-ups, whatever the number of webhooks
)

type ec2Request struct {
	Action     string `json:"action"`
	InstanceID string `json:"instance_id"`
}

// ec2Response is empty when no job is waiting.
type ec2Response struct {
	Image     string `json:"image,omitempty"`
	JITConfig string `json:"jit_config,omitempty"`
	Draining  bool   `json:"draining,omitempty"`
}

var ec2ID = regexp.MustCompile(`^i-[0-9a-f]{17}$`)

// wakeEC2 starts the instance if it is not running. The scheduled retry calls
// it again while requests are pending, which recovers a failed wake-up.
func (a *app) wakeEC2(ctx context.Context) error {
	due, err := a.jobs.claimSweep(ctx, "wake-ec2", time.Now().Unix(), wakeEvery)
	if err != nil || !due {
		return err
	}
	_, err = a.ec2.client.SetDesiredCapacity(ctx, &autoscaling.SetDesiredCapacityInput{
		AutoScalingGroupName: &a.ec2.group,
		DesiredCapacity:      aws.Int32(1),
	})
	return err
}

// handleEC2Worker serves the instance. Only its instance profile may invoke
// this function; the public webhook function never dispatches these requests.
func (a *app) handleEC2Worker(ctx context.Context, request ec2Request) (ec2Response, error) {
	if !ec2ID.MatchString(request.InstanceID) || (request.Action != ec2Next && request.Action != ec2Drain) {
		return ec2Response{}, fmt.Errorf("invalid EC2 runner request")
	}
	if err := a.ec2.checkInService(ctx, request.InstanceID); err != nil {
		return ec2Response{}, err
	}
	reclaimed, err := a.interrupted(ctx, request.InstanceID)
	if err != nil {
		return ec2Response{}, err
	}
	var j job
	found := false
	if !reclaimed { // a new job would die with the instance
		if j, found, err = a.nextEC2Job(ctx); err != nil {
			return ec2Response{}, err
		}
	}
	if found {
		r := a.Routes[j.Route]
		secret, err := a.readSecret(ctx, r.SecretARN)
		if err != nil {
			return ec2Response{}, err
		}
		jit, err := a.githubJIT(ctx, r, secret, j, "ec2-"+request.InstanceID+"-"+randomTicket()[:12])
		if err != nil {
			return ec2Response{}, err
		}
		log.Printf("%s runs %s for %s", request.InstanceID, j.Profile.Name, j.Repository)
		return ec2Response{Image: j.Profile.Image, JITConfig: jit}, nil
	}
	if request.Action == ec2Next && !reclaimed {
		return ec2Response{}, nil
	}
	// Terminating the caller by ID keeps a late retry from stopping a newer
	// instance, which lowering the desired capacity could do.
	_, err = a.ec2.client.TerminateInstanceInAutoScalingGroup(ctx, &autoscaling.TerminateInstanceInAutoScalingGroupInput{
		InstanceId:                     &request.InstanceID,
		ShouldDecrementDesiredCapacity: aws.Bool(true),
	})
	return ec2Response{Draining: err == nil}, err
}

func (p ec2Pool) checkInService(ctx context.Context, id string) error {
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.group},
	})
	if err != nil {
		return err
	}
	for _, group := range out.AutoScalingGroups {
		for _, instance := range group.Instances {
			if aws.ToString(instance.InstanceId) == id && instance.LifecycleState == types.LifecycleStateInService {
				return nil
			}
		}
	}
	return fmt.Errorf("%s is not in service in %s", id, p.group)
}

// nextEC2Job leases the first request whose job is still queued on GitHub and
// drops the ones that no longer need a runner. A lookup failure is reported
// only when no other job is found, so that the instance does not drain.
func (a *app) nextEC2Job(ctx context.Context) (job, bool, error) {
	now := time.Now().Unix()
	pending, err := a.jobs.due(ctx, pendingLaunch, now)
	if err != nil {
		return job{}, false, err
	}
	var failures error
	for _, j := range pending {
		acquired, err := a.jobs.lease(ctx, j, now)
		if err != nil {
			return job{}, false, err
		}
		if !acquired {
			continue
		}
		status := "gone"
		if r, ok := a.Routes[j.Route]; ok && now < j.LaunchBy {
			if status, err = a.githubJobStatus(ctx, r, j); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
		}
		switch status {
		case "queued":
			return j, true, nil
		case "in_progress", "completed", "cancelled", "gone":
			if err := a.jobs.finish(ctx, j.ID, pendingLaunch); err != nil {
				return job{}, false, err
			}
		}
	}
	return job{}, false, failures
}
