package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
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
	ec2Next   = "next"   // ask for a job
	ec2Spare  = "spare"  // same, or terminate the instance if another one remains
	ec2Drain  = "drain"  // same, or terminate the instance
	ec2Failed = "failed" // report that the runner of a request could not start
)

type ec2Request struct {
	Action     string `json:"action"`
	InstanceID string `json:"instance_id"`
	RequestID  string `json:"request_id"` // of the failed launch
}

func (r ec2Request) valid() bool {
	switch r.Action {
	case ec2Next, ec2Spare, ec2Drain:
	case ec2Failed:
		if r.RequestID == "" {
			return false
		}
	default:
		return false
	}
	return ec2ID.MatchString(r.InstanceID)
}

// ec2Response is empty when no job is waiting.
type ec2Response struct {
	Image     string `json:"image,omitempty"`
	JITConfig string `json:"jit_config,omitempty"`
	RequestID string `json:"request_id,omitempty"` // to report a failed launch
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
	now := time.Now().Unix()
	if !request.valid() {
		return ec2Response{}, fmt.Errorf("invalid EC2 runner request")
	}
	surplus, err := a.ec2.checkInService(ctx, request.InstanceID)
	if err != nil {
		return ec2Response{}, err
	}
	// The call is recorded before anything can fail: during a GitHub outage the
	// instance is not silent.
	if err := a.recordCall(ctx, request.InstanceID, now, false); err != nil {
		return ec2Response{}, err
	}
	if request.Action == ec2Failed {
		return ec2Response{}, a.reportFailedLaunch(ctx, request.RequestID)
	}
	reclaimed, err := a.jobs.interrupted(ctx, request.InstanceID)
	if err != nil {
		return ec2Response{}, err
	}
	if !reclaimed { // a new job would die with the instance
		response, found, err := a.nextEC2Job(ctx, request.InstanceID)
		if err != nil || found {
			return response, err
		}
	}
	stays := request.Action == ec2Next || request.Action == ec2Spare && !surplus
	if stays && !reclaimed {
		return ec2Response{}, nil
	}
	err = a.ec2.terminate(ctx, request.InstanceID)
	return ec2Response{Draining: err == nil}, err
}

// terminate stops one instance by ID. This keeps a late retry from stopping a
// newer instance, which lowering the desired capacity could do.
func (p ec2Pool) terminate(ctx context.Context, id string) error {
	_, err := p.client.TerminateInstanceInAutoScalingGroup(ctx, &autoscaling.TerminateInstanceInAutoScalingGroupInput{
		InstanceId:                     &id,
		ShouldDecrementDesiredCapacity: aws.Bool(true),
	})
	return err
}

// checkInService fails when the group does not use the instance. An instance is
// surplus when another one has a lower ID: idle instances that ask at the same
// time agree on the one that stays.
func (p ec2Pool) checkInService(ctx context.Context, id string) (surplus bool, err error) {
	ids, err := p.inService(ctx)
	if err != nil {
		return false, err
	}
	if !slices.Contains(ids, id) {
		return false, fmt.Errorf("%s is not in service in %s", id, p.group)
	}
	return slices.Min(ids) < id, nil
}

// inService returns the IDs of the instances in service.
func (p ec2Pool) inService(ctx context.Context) ([]string, error) {
	out, err := p.client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{p.group},
	})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, group := range out.AutoScalingGroups {
		for _, instance := range group.Instances {
			if instance.LifecycleState == types.LifecycleStateInService {
				ids = append(ids, aws.ToString(instance.InstanceId))
			}
		}
	}
	return ids, nil
}

// nextEC2Job leases the first request whose job is still queued on GitHub and
// prepares its runner. It drops the requests that no longer need a runner. A
// lookup failure is reported only when no other job is found, so that the
// instance does not drain.
func (a *app) nextEC2Job(ctx context.Context, instanceID string) (ec2Response, bool, error) {
	now := time.Now().Unix()
	pending, err := a.jobs.due(ctx, pendingLaunch, now)
	if err != nil {
		return ec2Response{}, false, err
	}
	var failures error
	for _, j := range pending {
		acquired, err := a.jobs.lease(ctx, j, now)
		if err != nil {
			return ec2Response{}, false, err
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
			response, err := a.launch(ctx, instanceID, j)
			if !refusedByGitHub(err) {
				return response, err == nil, err
			}
			// The other requests, maybe of other routes, are still served.
			log.Printf("no JIT configuration for %s: %v", j.Repository, err)
			if err := a.postponeLaunch(ctx, j); err != nil {
				return ec2Response{}, false, err
			}
		case "in_progress", "completed", "cancelled", "gone":
			if err := a.jobs.drop(ctx, j.ID); err != nil {
				return ec2Response{}, false, err
			}
		}
	}
	return ec2Response{}, false, failures
}

// launch registers a runner for the job and marks the instance as busy.
func (a *app) launch(ctx context.Context, instanceID string, j job) (ec2Response, error) {
	r, p := a.Routes[j.Route], a.Profiles[j.Profile]
	secret, err := a.readSecret(ctx, r.SecretARN)
	if err != nil {
		return ec2Response{}, err
	}
	jit, err := a.githubJIT(ctx, r, secret, j, p.Labels, "ec2-"+instanceID+"-"+randomSuffix())
	if err != nil {
		return ec2Response{}, err
	}
	// Without this record the scaler could terminate the instance during a long
	// job, so the job is not handed out if it fails.
	if err := a.recordCall(ctx, instanceID, time.Now().Unix(), true); err != nil {
		return ec2Response{}, err
	}
	// Until the runner starts, GitHub still reports the job as queued.
	if err := a.jobs.reserve(ctx, j.ID, time.Now().Add(startTime).Unix()); err != nil {
		return ec2Response{}, err
	}
	log.Printf("%s runs %s for %s", instanceID, j.Profile, j.Repository)
	return ec2Response{Image: p.Image, JITConfig: jit, RequestID: j.ID}, nil
}

// refusedByGitHub reports an answer that a quick retry will not change, such as
// a missing permission. A 401 or a rate limit is treated as an outage.
func refusedByGitHub(err error) bool {
	var failure *githubError
	return errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 &&
		failure.Status != http.StatusUnauthorized && !failure.RateLimited
}

// reportFailedLaunch handles the report of an instance that could not start the
// runner of a request. The request may be gone: another runner took its job.
func (a *app) reportFailedLaunch(ctx context.Context, requestID string) error {
	j, found, err := a.jobs.find(ctx, requestID)
	if err != nil || !found || j.Pending != pendingLaunch {
		return err
	}
	return a.postponeLaunch(ctx, j)
}

// postponeLaunch counts a failed launch and delays the next one. It never gives
// up, so that the end of a registry outage is noticed. The number of tries is
// still bounded, about 30, because GitHub cancels a job that waits for a day.
func (a *app) postponeLaunch(ctx context.Context, j job) error {
	j.Failures++
	delay := launchBackoff(j.Failures)
	log.Printf("failed launch %d of request %s, next try in %s", j.Failures, j.ID, delay)
	j.RetryAt = time.Now().Add(delay).Unix()
	return a.jobs.postpone(ctx, j)
}

// launchBackoff doubles from one minute up to one hour.
func launchBackoff(failures int64) time.Duration {
	return min(time.Minute<<min(failures-1, 6), time.Hour)
}

// backingOff reports whether the request waits after a failed launch. The next
// attempt does not tell, because it is also delayed while an instance starts the
// runner of the request. That job still needs its instance.
func (j job) backingOff(now time.Time) bool { return j.RetryAt > now.Unix() }

func randomSuffix() string {
	bytes := make([]byte, 6)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}
