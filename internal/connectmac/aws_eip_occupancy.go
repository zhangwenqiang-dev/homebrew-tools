package connectmac

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	awsEIPTag        = "cm-eip-allocation"
	awsAllocationTag = "cm-allocation-token"
)

func macEIPKey(identity CallerIdentity, plan MacPlan) (awsEIPKey, error) {
	if identity.Account == "" || plan.Region == "" || plan.ElasticIPAllocationID == "" {
		return awsEIPKey{}, errors.New("AWS account, Region and EIP allocation ID are required for the Mac occupancy lock")
	}
	return awsEIPKey{Account: identity.Account, Region: plan.Region, AllocationID: plan.ElasticIPAllocationID}, nil
}

func (s AWSService) acquireMacEIP(ctx context.Context, client AWSClient, plan MacPlan) (awsEIPGuard, error) {
	if s.LockAWSEIP == nil {
		return nil, nil
	}
	identity, err := client.CallerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	key, err := macEIPKey(identity, plan)
	if err != nil {
		return nil, err
	}
	guard, err := s.LockAWSEIP(ctx, key)
	if err == nil {
		s.progress("aws_open phase=eip_lock_acquired region=%s eip_allocation=%s", key.Region, key.AllocationID)
	}
	return guard, err
}

func readMacEIPState(ctx context.Context, client AWSClient, plan MacPlan, state awsEIPOccupancy, status AWSStatus) (awsEIPOccupancy, AWSStatus, error) {
	// Discover tagged hosts even if the Profile name changed or the EIP was
	// disassociated. Legacy hosts still use the normal managed resource lookup.
	hosts, err := client.DescribeAllHosts(ctx)
	if err != nil {
		return state, status, err
	}
	for _, host := range hosts {
		taggedEIP := hasTag(host.Tags, awsEIPTag, plan.ElasticIPAllocationID)
		legacyOwner := !slices.ContainsFunc(host.Tags, func(tag AWSTagConfig) bool { return tag.Key == awsEIPTag }) &&
			hasTag(host.Tags, "cm-managed", "true") && hasTag(host.Tags, "cm-account-email", plan.AccountEmail)
		if !taggedEIP && !legacyOwner {
			continue
		}
		if taggedEIP && state.AllocationToken != "" && state.HostID == "" && hasTag(host.Tags, awsAllocationTag, state.AllocationToken) {
			if slices.ContainsFunc(status.Hosts, func(existing DedicatedHostStatus) bool {
				return existing.HostID != host.HostID && !isTerminalHostState(existing.State)
			}) {
				return state, status, errors.New("multiple Mac hosts found while reconciling an incomplete allocation")
			}
			state.AllocationToken, state.HostID = "", host.HostID
		}
		if !slices.ContainsFunc(status.Hosts, func(existing DedicatedHostStatus) bool { return existing.HostID == host.HostID }) {
			status.Hosts = append(status.Hosts, host)
		}
	}
	if state.AllocationToken != "" && state.HostID == "" {
		return state, status, fmt.Errorf("AWS outcome for allocation %s is unknown; reconcile before allocating another host", state.AllocationToken)
	}
	if state.HostID != "" {
		host, err := client.DescribeHostByID(ctx, state.HostID)
		if err != nil {
			return state, status, fmt.Errorf("verify occupied host %s: %w", state.HostID, err)
		}
		if isTerminalHostState(host.State) {
			state = awsEIPOccupancy{}
		}
		index := slices.IndexFunc(status.Hosts, func(existing DedicatedHostStatus) bool { return existing.HostID == host.HostID })
		if index < 0 {
			status.Hosts = append(status.Hosts, host)
		} else {
			status.Hosts[index] = host
		}
	}
	active := filterTerminalAWSStatus(status)
	if len(active.Hosts) > 1 || len(active.Instances) > 1 {
		return state, status, errors.New("multiple active Mac hosts or instances for this EIP; reconcile before continuing")
	}
	if len(active.Hosts) == 1 {
		host := active.Hosts[0]
		boundToDifferentEIP := slices.ContainsFunc(host.Tags, func(tag AWSTagConfig) bool {
			return tag.Key == awsEIPTag && tag.Value != plan.ElasticIPAllocationID
		})
		if boundToDifferentEIP || !managedTagsMatch(host.Tags, plan) {
			return state, status, fmt.Errorf("EIP %s is occupied by host %s owned by another profile", plan.ElasticIPAllocationID, host.HostID)
		}
		state.HostID = host.HostID
	}
	return state, status, nil
}

func reconcileMacEIP(ctx context.Context, client AWSClient, plan MacPlan, guard awsEIPGuard) (awsEIPOccupancy, AWSStatus, error) {
	state, err := guard.load(ctx)
	if err != nil {
		return state, AWSStatus{}, err
	}
	status, err := client.DescribeStatus(ctx, plan)
	if err != nil {
		return state, status, err
	}
	resolved, status, err := readMacEIPState(ctx, client, plan, state, status)
	if ledger, ok := guard.(macCostLedger); ok && err == nil {
		for _, host := range status.Hosts {
			if !host.ReleasedAt.IsZero() && isTerminalHostState(host.State) {
				// An AWS timestamp also recovers a close that could not be written
				// when the release request originally completed.
				_ = ledger.closeMacCost(ctx, host.HostID, host.ReleasedAt)
			}
		}
	}
	if err == nil && resolved != state {
		err = guard.save(ctx, resolved)
	}
	return resolved, status, err
}

var errMacCapacityRejected = errors.New("dedicated host capacity rejected before allocation")

func (s AWSService) allocateMacHost(ctx context.Context, client AWSClient, plan MacPlan, candidate AWSCreateAttempt, guard awsEIPGuard) (string, error) {
	if guard == nil {
		return client.AllocateHost(ctx, plan, candidate.AvailabilityZoneID, candidate.InstanceType)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(nonce[:])
	if err := guard.save(ctx, awsEIPOccupancy{AllocationToken: token}); err != nil {
		return "", err
	}
	plan.AllocationClientToken = token
	plan.Tags = append(slices.Clone(plan.Tags), AWSTagConfig{Key: awsEIPTag, Value: plan.ElasticIPAllocationID},
		AWSTagConfig{Key: awsAllocationTag, Value: token})
	hostID, err := client.AllocateHost(ctx, plan, candidate.AvailabilityZoneID, candidate.InstanceType)
	if err != nil {
		// Leave the durable intent in place if AWS might have accepted the
		// request. Only explicit capacity/quota rejections prove no allocation.
		var apiError interface{ ErrorCode() string }
		if hostID == "" && errors.As(err, &apiError) {
			switch apiError.ErrorCode() {
			case "InsufficientHostCapacity", "InsufficientCapacityOnHost":
				if clearErr := guard.save(ctx, awsEIPOccupancy{}); clearErr != nil {
					return "", errors.Join(err, clearErr)
				}
				return "", errors.Join(err, errMacCapacityRejected)
			case "DedicatedHostLimitExceeded", "HostLimitExceeded":
				return "", errors.Join(err, guard.save(ctx, awsEIPOccupancy{}))
			}
		}
		return hostID, fmt.Errorf("allocation outcome remains reserved for EIP %s (token %s): %w", plan.ElasticIPAllocationID, token, err)
	}
	if hostID == "" {
		return "", errors.New("AWS returned no host ID; allocation intent retained for reconciliation")
	}
	if err := guard.save(ctx, awsEIPOccupancy{HostID: hostID}); err != nil {
		return hostID, fmt.Errorf("host %s allocated; stop and reconcile occupancy: %w", hostID, err)
	}
	if ledger, ok := guard.(macCostLedger); ok {
		if err := ledger.recordMacCost(ctx, plan, candidate, hostID, time.Now()); err != nil {
			s.progress("Mac cost recording failed for host %s", hostID)
		}
	}
	s.progress("aws_open phase=occupancy_recorded host=%s eip_allocation=%s", hostID, plan.ElasticIPAllocationID)
	return hostID, nil
}

func (a App) withAWSEIPOccupancy() App {
	if a.AWSService.LockAWSEIP != nil {
		return a
	}
	store, ok := a.MemberStore.(MySQLMemberStore)
	if !ok {
		var err error
		store, ok, err = NewMySQLMemberStoreFromEnv()
		if err != nil {
			a.AWSService.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) {
				return nil, err
			}
			return a
		}
	}
	if ok {
		a.AWSService.LockAWSEIP = store.lockAWSEIP
		a.AWSService.ReadAWSEIP = store.readAWSEIP
	}
	return a
}

func (a App) requireSharedAWSEIPForRemote(cfg Config) App {
	if a.AWSService.LockAWSEIP == nil && (a.RemoteUserAPI || cfg.Server.UserAPI != "") {
		a.AWSService.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) {
			return nil, errors.New("remote managed Mac operations require the shared EIP lock; confirm from the CM server")
		}
	}
	return a
}
