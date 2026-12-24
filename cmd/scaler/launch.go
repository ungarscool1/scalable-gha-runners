package main

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms/types"

	"github.com/ungarscool1/scalable-gha-runners/internal/runnerapi"
)

const (
	pendingLaunch = "launch"
	pendingStop   = "stop"
)

func (a *app) launch(ctx context.Context, j job) error {
	now := time.Now().Unix()
	if now >= j.LaunchBy {
		if err := a.jobs.releaseSlot(ctx, j.ID); err != nil {
			return err
		}
		if err := a.jobs.finish(ctx, j.ID, pendingLaunch); err != nil {
			return err
		}
		log.Printf("launch window expired for %s (%s), the forge job stays queued", j.ID, j.Repository)
		return nil
	}
	if a.ec2 != nil {
		return a.wakeEC2(ctx)
	}
	acquired, err := a.jobs.lease(ctx, j, now)
	if err != nil || !acquired {
		return err
	}
	if r, ok := a.Routes[j.Route]; ok && r.Provider == "github" && j.JobID > 0 {
		status, err := a.githubJobStatus(ctx, r, j)
		if err != nil {
			return err
		}
		// A runner takes any queued job of its repository, not the one it was
		// launched for. A job that another runner already started or finished
		// has therefore used up a VM meant for a different job, and still
		// needs its own VM. Only a cancelled or deleted job needs none.
		if status == "cancelled" || status == "gone" {
			if err := a.jobs.releaseSlot(ctx, j.ID); err != nil {
				return err
			}
			log.Printf("job %s of %s is %s on GitHub, no VM needed", j.ID, j.Repository, status)
			return a.jobs.finish(ctx, j.ID, pendingLaunch)
		}
	}
	if j.Profile.MaxConcurrent > 0 {
		held, err := a.jobs.acquireSlot(ctx, j, now)
		if err != nil {
			return err
		}
		if !held {
			// The retry schedule picks the job up again once a runner exits,
			// until its launch window closes.
			log.Printf("profile %s is at its limit of %d runners, %s waits", j.Profile.Name, j.Profile.MaxConcurrent, j.ID)
			return nil
		}
	}
	parameters, err := json.Marshal(runnerapi.Start{
		Ticket:      runnerapi.Ticket{Job: j.ID, Value: j.Ticket},
		CallbackURL: j.CallbackURL,
	})
	if err != nil {
		return err
	}

	p := j.Profile
	out, err := a.microvms.RunMicrovm(ctx, &lambdamicrovms.RunMicrovmInput{
		ClientToken:              aws.String(j.ClientToken),
		ImageIdentifier:          aws.String(p.ImageARN),
		ImageVersion:             aws.String(p.ImageVersion),
		IngressNetworkConnectors: []string{p.IngressConnector},
		EgressNetworkConnectors:  []string{p.EgressConnector},
		ExecutionRoleArn:         aws.String(p.ExecutionRole),
		MaximumDurationInSeconds: aws.Int32(p.MaximumSeconds),
		RunHookPayload:           aws.String(string(parameters)),
		Logging: &types.LoggingMemberCloudWatch{Value: types.CloudWatchLogging{
			LogGroup: aws.String(p.LogGroup),
		}},
	})
	if err != nil {
		var quota *types.ServiceQuotaExceededException
		if errors.As(err, &quota) {
			return fmt.Errorf("AWS MicroVM quota reached, waiting for a runner to exit: %w", err)
		}
		return fmt.Errorf("RunMicrovm: %w", err)
	}
	id := aws.ToString(out.MicrovmId)
	if id == "" {
		return fmt.Errorf("RunMicrovm returned no ID")
	}
	if err := a.jobs.recordVM(ctx, j.ID, id); err != nil {
		return err
	}
	log.Printf("launch %s accepted as %s", j.ID, id)
	return nil
}

func (a *app) complete(ctx context.Context, req events.LambdaFunctionURLRequest) events.LambdaFunctionURLResponse {
	var input runnerapi.Completion
	body, valid := requestBody(req, 1024)
	if !valid || json.Unmarshal(body, &input) != nil || !code.MatchString(input.Job) || !code.MatchString(input.Value) {
		return response(400)
	}
	switch input.Result {
	case "finished", "runner_failed", "bootstrap_failed":
	default:
		return response(400)
	}

	j, err := a.jobs.get(ctx, input.Job)
	if err != nil {
		return failed("read launch request", err)
	}
	if j.ID == "" || !hmac.Equal([]byte(j.Ticket), []byte(input.Value)) {
		return response(403)
	}
	if j.MicroVMID == "" {
		// RunMicrovm may dispatch /run before the controller saves its response.
		return response(503)
	}
	if j.Terminated || j.Pending == pendingStop {
		return response(202)
	}
	queued, err := a.jobs.queueStop(ctx, j.ID, time.Now().Unix())
	if err != nil {
		return failed("save termination request", err)
	}
	if queued {
		log.Printf("runner %s in %s reported %s", j.ID, j.MicroVMID, input.Result)
		j.Pending = pendingStop
		quick, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := a.stop(quick, j); err != nil {
			log.Printf("termination for %s will be retried: %v", j.ID, err)
		}
	}
	return response(202)
}

func (a *app) stop(ctx context.Context, j job) error {
	acquired, err := a.jobs.lease(ctx, j, time.Now().Unix())
	if err != nil || !acquired {
		return err
	}
	_, err = a.microvms.TerminateMicrovm(ctx, &lambdamicrovms.TerminateMicrovmInput{
		MicrovmIdentifier: aws.String(j.MicroVMID),
	})
	var missing *types.ResourceNotFoundException
	if err != nil && !errors.As(err, &missing) {
		return fmt.Errorf("TerminateMicrovm: %w", err)
	}
	log.Printf("termination accepted for %s", j.MicroVMID)
	if err := a.jobs.releaseSlot(ctx, j.ID); err != nil {
		return err
	}
	return a.jobs.finish(ctx, j.ID, pendingStop)
}

func (a *app) retryWork(ctx context.Context) error {
	a.redeliverFailed(ctx)
	a.backfillQueued(ctx)
	expired, err := a.jobs.expiredSlots(ctx, time.Now().Unix())
	if err != nil {
		log.Printf("list expired runner slots: %v", err)
	}
	for _, j := range expired {
		if err := a.jobs.releaseSlot(ctx, j.ID); err != nil {
			log.Printf("release expired slot of %s: %v", j.ID, err)
			continue
		}
		log.Printf("released the slot of %s in profile %s after its maximum duration", j.ID, j.Slot)
	}
	for _, phase := range []string{pendingStop, pendingRerun, pendingLaunch} {
		jobs, err := a.jobs.due(ctx, phase, time.Now().Unix())
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 3*time.Second {
				return nil
			}
			attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
			fn := a.launch
			switch phase {
			case pendingStop:
				fn = a.stop
			case pendingRerun:
				fn = a.rerun
			}
			err := fn(attempt, j)
			cancel()
			if err != nil {
				log.Printf("%s for %s will be retried: %v", phase, j.ID, err)
			}
		}
	}
	return nil
}
