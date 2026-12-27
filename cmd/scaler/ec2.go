package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

// The controller grows an Auto Scaling group with the queue, and its instances
// ask a second Lambda for jobs until the queue stays empty.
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
	ec2Spare = "spare" // same, or terminate the instance if another one remains
	ec2Drain = "drain" // same, or terminate the instance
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

// startTime is how long a job is kept for the instance that received it. It
// covers the pull of the image. A runner that did not start by then is replaced.
const startTime = 3 * time.Minute

var ec2ID = regexp.MustCompile(`^i-[0-9a-f]{17}$`)

// grow starts instances until there is one per job, up to the maximum size of
// the group. The pull calls it every minute while jobs are queued, which
// recovers a failed start.
//
// It never lowers the capacity: Auto Scaling would choose the instance to stop,
// maybe one that runs a job. Instances leave by themselves when they are idle.
func (p ec2Pool) grow(ctx context.Context, jobs int) error {
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.group},
	})
	if err != nil {
		return err
	}
	if len(out.AutoScalingGroups) != 1 {
		return fmt.Errorf("group %s not found", p.group)
	}
	group := out.AutoScalingGroups[0]
	current, target := int(aws.ToInt32(group.DesiredCapacity)), min(jobs, int(aws.ToInt32(group.MaxSize)))
	if target <= current {
		return nil
	}
	log.Printf("%d jobs need an instance: growing from %d to %d", jobs, current, target)
	_, err = p.client.SetDesiredCapacity(ctx, &autoscaling.SetDesiredCapacityInput{
		AutoScalingGroupName: &p.group,
		DesiredCapacity:      aws.Int32(int32(target)),
	})
	return err
}

// handleEC2Worker serves the instances. Only their instance profile may invoke
// this function.
func (a *app) handleEC2Worker(ctx context.Context, request ec2Request) (ec2Response, error) {
	if !ec2ID.MatchString(request.InstanceID) || !slices.Contains([]string{ec2Next, ec2Spare, ec2Drain}, request.Action) {
		return ec2Response{}, fmt.Errorf("invalid EC2 runner request")
	}
	surplus, err := a.ec2.checkInService(ctx, request.InstanceID)
	if err != nil {
		return ec2Response{}, err
	}
	reclaimed, err := a.jobs.interrupted(ctx, request.InstanceID)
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
		p := a.Profiles[j.Profile]
		jit, err := a.githubJIT(ctx, r, secret, j, p.Labels, "ec2-"+request.InstanceID+"-"+randomSuffix())
		if err != nil {
			return ec2Response{}, err
		}
		// Until the runner starts, GitHub still reports the job as queued.
		if err := a.jobs.reserve(ctx, j.ID, time.Now().Add(startTime).Unix()); err != nil {
			return ec2Response{}, err
		}
		log.Printf("%s runs %s for %s", request.InstanceID, j.Profile, j.Repository)
		return ec2Response{Image: p.Image, JITConfig: jit}, nil
	}
	stays := request.Action == ec2Next || request.Action == ec2Spare && !surplus
	if stays && !reclaimed {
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

// checkInService fails when the group does not use the instance. An instance is
// surplus when another one has a lower ID: idle instances that ask at the same
// time agree on the one that stays.
func (p ec2Pool) checkInService(ctx context.Context, id string) (surplus bool, err error) {
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.group},
	})
	if err != nil {
		return false, err
	}
	found := false
	for _, group := range out.AutoScalingGroups {
		for _, instance := range group.Instances {
			if instance.LifecycleState != types.LifecycleStateInService {
				continue
			}
			other := aws.ToString(instance.InstanceId)
			found = found || other == id
			surplus = surplus || other < id
		}
	}
	if !found {
		return false, fmt.Errorf("%s is not in service in %s", id, p.group)
	}
	return surplus, nil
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
		r, routed := a.Routes[j.Route]
		if _, ok := a.Profiles[j.Profile]; ok && routed {
			if status, err = a.githubJobStatus(ctx, r, j); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
		}
		switch status {
		case "queued":
			return j, true, nil
		case "in_progress", "completed", "cancelled", "gone":
			if err := a.jobs.drop(ctx, j.ID); err != nil {
				return job{}, false, err
			}
		}
	}
	return job{}, false, failures
}

func randomSuffix() string {
	bytes := make([]byte, 6)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}
