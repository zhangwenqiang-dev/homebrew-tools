package connectmac

import (
	"context"
	"errors"
	"fmt"
	"time"
)

func (s AWSService) Destroy(ctx context.Context, profile Profile) (MacPlan, AWSDestroyResult, error) {
	plan, err := s.Plan(profile)
	if err != nil {
		return MacPlan{}, AWSDestroyResult{}, err
	}
	client, err := s.client(ctx, plan)
	if err != nil {
		return MacPlan{}, AWSDestroyResult{}, err
	}
	s.progress("aws_release phase=lock_eip")
	guard, err := s.acquireMacEIP(ctx, client, plan)
	if err != nil {
		return MacPlan{}, AWSDestroyResult{}, err
	}
	s.progress("aws_release phase=verify_resources")
	var status AWSStatus
	if guard == nil {
		status, err = client.DescribeStatus(ctx, plan)
	} else {
		defer guard.close()
		var state awsEIPOccupancy
		state, status, err = reconcileMacEIP(ctx, client, plan, guard)
		if err == nil {
			active := filterTerminalAWSStatus(status)
			for _, instance := range active.Instances {
				if state.HostID == "" || !managedTagsMatch(instance.Tags, plan) || instance.HostID != state.HostID {
					return MacPlan{}, AWSDestroyResult{}, fmt.Errorf("cannot release EIP %s: instance %s is not verified on its occupied host", plan.ElasticIPAllocationID, instance.InstanceID)
				}
			}
			if state.HostID != "" && !state.Releasing {
				state.Releasing = true
				err = guard.save(ctx, state)
			}
		}
	}
	if err != nil {
		return MacPlan{}, AWSDestroyResult{}, err
	}
	result := AWSDestroyResult{RetainedElasticIP: status.ElasticIP}
	for _, instance := range status.Instances {
		if isTerminalInstanceState(instance.State) {
			result.SkippedInstances = append(result.SkippedInstances, fmt.Sprintf("%s:%s", instance.InstanceID, instance.State))
			continue
		}
		if !managedTagsMatch(instance.Tags, plan) {
			return MacPlan{}, AWSDestroyResult{}, AWSSafetyError{Cause: fmt.Errorf("refuse to terminate instance %s because required safety tags do not match: %s", instance.InstanceID, managedTagsMismatch(instance.Tags, plan))}
		}
		if status.ElasticIP.AssociationID != "" && status.ElasticIP.InstanceID == instance.InstanceID {
			s.progress("aws_release phase=disassociate_eip instance=%s", instance.InstanceID)
			s.progress("Disassociating Elastic IP %s from instance %s", status.ElasticIP.AssociationID, instance.InstanceID)
			if err := client.DisassociateElasticIP(ctx, status.ElasticIP.AssociationID); err != nil {
				return MacPlan{}, result, err
			}
			result.DisassociatedElasticIP = true
		}
		s.progress("aws_release phase=terminate_instance instance=%s", instance.InstanceID)
		s.progress("Terminating EC2 instance %s and waiting for AWS termination", instance.InstanceID)
		if err := client.TerminateInstance(ctx, instance.InstanceID); err != nil {
			return MacPlan{}, result, AWSDestroyPartialError{Result: result, Cause: err}
		}
		s.progress("aws_release phase=wait_instance_termination instance=%s", instance.InstanceID)
		if err := s.waitInstanceTerminated(ctx, client, plan, instance.InstanceID); err != nil {
			return MacPlan{}, result, AWSDestroyPartialError{Result: result, Cause: err}
		}
		s.progress("EC2 instance %s is terminated", instance.InstanceID)
		result.TerminatedInstances = append(result.TerminatedInstances, instance.InstanceID)
	}
	for _, host := range status.Hosts {
		if isTerminalHostState(host.State) {
			result.SkippedHosts = append(result.SkippedHosts, fmt.Sprintf("%s:%s", host.HostID, host.State))
			continue
		}
		if !managedTagsMatch(host.Tags, plan) {
			return MacPlan{}, AWSDestroyResult{}, AWSSafetyError{Cause: fmt.Errorf("refuse to release host %s because required safety tags do not match: %s", host.HostID, managedTagsMismatch(host.Tags, plan))}
		}
		if guard != nil && len(result.TerminatedInstances) > 0 {
			result.DeferredHosts = append(result.DeferredHosts, AWSDeferredHost{
				HostID: host.HostID, State: emptyStatus(host.State),
				Reason: "repeat release after AWS finishes the Mac host transition",
			})
			continue
		}
		released, reason, err := s.releaseHostWithRetry(ctx, client, plan, host)
		if err != nil {
			return MacPlan{}, result, AWSDestroyPartialError{Result: result, Cause: err}
		}
		if !released {
			result.DeferredHosts = append(result.DeferredHosts, AWSDeferredHost{
				HostID: host.HostID,
				State:  emptyStatus(host.State),
				Reason: reason,
			})
			continue
		}
		if ledger, ok := guard.(macCostLedger); ok {
			if err := ledger.closeMacCost(ctx, host.HostID, time.Now()); err != nil {
				s.progress("Mac cost close failed for host %s", host.HostID)
			}
		}
		result.ReleasedHosts = append(result.ReleasedHosts, host.HostID)
	}
	return plan, result, nil
}
func (s AWSService) waitInstanceTerminated(ctx context.Context, client AWSClient, plan MacPlan, instanceID string) error {
	timeout := s.DestroyTimeout
	if timeout == 0 {
		timeout = 45 * time.Minute
	}
	interval := s.DestroyPollInterval
	if interval == 0 {
		interval = 30 * time.Second
	}
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		status, err := client.DescribeStatus(ctx, plan)
		if err != nil {
			return err
		}
		instance, ok := findInstanceStatus(status, instanceID)
		if !ok || isTerminalInstanceState(instance.State) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for EC2 instance %s termination; last state=%s", instanceID, emptyStatus(instance.State))
		}
		s.progress("Waiting for EC2 termination: instance=%s state=%s elapsed=%s; retry in %s", instanceID, emptyStatus(instance.State), roundDuration(time.Since(start)), interval)
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func findInstanceStatus(status AWSStatus, instanceID string) (InstanceStatus, bool) {
	for _, instance := range status.Instances {
		if instance.InstanceID == instanceID {
			return instance, true
		}
	}
	return InstanceStatus{}, false
}
func roundDuration(value time.Duration) time.Duration {
	if value < time.Second {
		return 0
	}
	return value.Round(time.Second)
}

// Terminal hosts are filtered before this gate. Do not mutate unknown or impaired hosts.
func canRequestHostRelease(host DedicatedHostStatus, attempted bool, now time.Time) bool {
	if len(host.InstanceIDs) > 0 {
		return false
	}
	if host.CreatedAt != "" {
		allocated, err := time.Parse(time.RFC3339, host.CreatedAt)
		if err != nil || !now.After(allocated.Add(24*time.Hour)) {
			return false
		}
	}
	switch host.State {
	case "pending":
		return !attempted
	case "available":
		return true
	case "configuring", "under-assessment", "permanent-failure", "released", "released-permanent-failure":
		return false
	default:
		return false
	}
}

func (s AWSService) releaseHostWithRetry(ctx context.Context, client AWSClient, plan MacPlan, host DedicatedHostStatus) (bool, string, error) {
	startedAt := time.Now()
	pendingAttempted := false
	timeout := s.DestroyTimeout
	if timeout == 0 {
		timeout = time.Hour
	}
	interval := s.DestroyPollInterval
	if interval == 0 {
		interval = time.Minute
	}
	deadline := startedAt.Add(timeout)
	var lastErr error
	for {
		// The original snapshot may predate EC2 termination or a previous Host release.
		fresh, readErr := client.DescribeStatus(ctx, plan)
		if readErr != nil {
			return false, "", readErr
		}
		found := false
		for _, candidate := range fresh.Hosts {
			if candidate.HostID != host.HostID {
				continue
			}
			if isTerminalHostState(candidate.State) {
				return true, "", nil
			}
			if !managedTagsMatch(candidate.Tags, plan) {
				return false, "", AWSSafetyError{Cause: fmt.Errorf("host ownership changed: %s", host.HostID)}
			}
			host = candidate
			found = true
			break
		}
		if !found {
			return false, "host no longer visible; verify release", nil
		}
		if len(filterTerminalAWSStatus(fresh).Instances) == 0 && canRequestHostRelease(host, pendingAttempted, time.Now()) {
			pendingAttempted = pendingAttempted || host.State == "pending"
			err := s.requestHostRelease(ctx, client, host)
			if err == nil {
				s.progress("Dedicated Host %s is released", host.HostID)
				return true, "", nil
			}
			if !hostReleaseTransitionInProgress(host, err) {
				return false, "", err
			}
			lastErr = err
		} else if lastErr == nil {
			return false, fmt.Sprintf("waiting for Host readiness: %s", host.State), nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		elapsed := time.Since(startedAt)
		retryInterval := hostReleaseRetryInterval(interval, elapsed)
		s.progress("aws_release phase=wait_host_release host=%s", host.HostID)
		s.progress("Dedicated Host cleanup is still in progress: host=%s state=%s elapsed=%s; recheck status in %s", host.HostID, emptyStatus(host.State), roundDuration(elapsed), retryInterval)
		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, fmt.Sprintf("release was attempted after EC2 termination but context ended while AWS Mac host transition was still in progress: %v", ctx.Err()), nil
		case <-timer.C:
		}
	}
	return false, fmt.Sprintf("release was attempted after EC2 termination but AWS Mac host transition was still in progress after %s: %v", timeout, lastErr), nil
}

func hostReleaseTransitionInProgress(_ DedicatedHostStatus, err error) bool {
	if err == nil {
		return false
	}
	var apiError autoReleaseAPIError
	if errors.As(err, &apiError) {
		return apiError.ErrorCode() == "Client.InvalidHost.Occupied"
	}
	return false
}

func hostReleaseRetryInterval(base, elapsed time.Duration) time.Duration {
	if base < time.Second {
		return base
	}
	if elapsed >= 30*time.Minute && base < 5*time.Minute {
		return 5 * time.Minute
	}
	if elapsed >= 10*time.Minute && base < 3*time.Minute {
		return 3 * time.Minute
	}
	return base
}

// Use the same fresh snapshot for the decision and the audit trail. The AWS
// request ID is assigned by EC2 and is available only after the response.
func (s AWSService) requestHostRelease(ctx context.Context, client AWSClient, host DedicatedHostStatus) error {
	started := time.Now().UTC()
	attempt := started.Format(time.RFC3339Nano)
	s.progress("aws_release phase=release_host event=request time=%s host=%s state=%s", attempt, host.HostID, host.State)
	id, err := client.ReleaseHost(ctx, host.HostID)
	result, code := "success", "-"
	if err != nil {
		result = "unconfirmed"
		var apiErr autoReleaseAPIError
		if errors.As(err, &apiErr) {
			code = apiErr.ErrorCode()
			result = "failed"
			if hostReleaseTransitionInProgress(host, err) {
				result = "deferred"
			}
		}
	}
	if id == "" {
		id = "-"
	}
	s.progress("aws_release phase=release_host event=response time=%s request_time=%s host=%s state_before=%s aws_request_id=%s result=%s error_code=%s", time.Now().UTC().Format(time.RFC3339Nano), attempt, host.HostID, host.State, id, result, code)
	return err
}
