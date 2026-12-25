package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// The Auto Scaling group only sees that its instances run, not that they serve
// jobs. The scaler therefore replaces an instance that stays silent, for
// example because cloud-init or its Docker daemon failed.
const (
	watchTimeout = 3 * time.Second // the pull needs most of the Lambda's time
	// A new instance installs its packages before its first call.
	startupLimit = 15 * time.Minute
	// An idle instance calls every 10 to 15 seconds.
	silenceLimit = 10 * time.Minute
)

// An instance is what the scaler and the worker remember of an EC2 instance.
type instance struct {
	ID        string `dynamodbav:"id"`
	FirstSeen int64  `dynamodbav:"first_seen"`
	LastCall  int64  `dynamodbav:"last_call"` // 0 before the first call
	Busy      bool   `dynamodbav:"busy"`      // the last call was given a job
}

func instanceKey(instanceID string) string { return "instance#" + instanceID }

// silence returns why the instance must be replaced, or nothing. An instance
// makes no call during a job, so a busy one is never replaced.
func (i instance) silence(now time.Time) string {
	starting, silent := now.Sub(time.Unix(i.FirstSeen, 0)), now.Sub(time.Unix(i.LastCall, 0))
	switch {
	case i.LastCall == 0 && starting >= startupLimit:
		return fmt.Sprintf("it never asked for a job in %s", starting.Round(time.Second))
	case i.LastCall != 0 && !i.Busy && silent >= silenceLimit:
		return fmt.Sprintf("it was idle and has been silent for %s", silent.Round(time.Second))
	}
	return ""
}

// replaceSilentInstances terminates the instances that do not serve jobs. The
// pull that follows grows the group again if jobs wait. A new instance has the
// whole startup limit to call, so a setup that always fails starts at most
// max_instances instances per startup limit.
func (a *app) replaceSilentInstances(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, watchTimeout)
	defer cancel()
	ids, err := a.ec2.inService(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		failed = errors.Join(failed, a.replaceIfSilent(ctx, id))
	}
	return failed
}

func (a *app) replaceIfSilent(ctx context.Context, id string) error {
	now := time.Now()
	seen, err := a.jobs.watch(ctx, id, now.Unix())
	if err != nil {
		return err
	}
	reason := seen.silence(now)
	if reason == "" {
		return nil
	}
	// From here on the worker refuses the instance, so it cannot receive a job
	// just before it is terminated. If it called since the read, it is kept.
	retired, err := a.jobs.retire(ctx, id, seen.LastCall)
	if err != nil || !retired {
		return err
	}
	log.Printf("terminating %s: %s", id, reason)
	return a.ec2.terminate(ctx, id)
}

// recordCall remembers a call of the instance, and whether it gets a job.
func (a *app) recordCall(ctx context.Context, id string, now int64, busy bool) error {
	recorded, err := a.jobs.recordCall(ctx, id, now, busy)
	if err == nil && !recorded {
		return fmt.Errorf("%s is being replaced or has called again", id)
	}
	return err
}
