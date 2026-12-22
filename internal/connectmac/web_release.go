package connectmac

import (
	"context"
	"errors"
	"time"
)

// Pin each confirmed release to the original resources across worker restarts.
type webReleaseTarget struct {
	Account, Region, AllocationID, HostID, InstanceID string
	Phase                                             string
	PendingAttempted                                  bool
	HostState                                         string
	WaitingSince                                      time.Time
	WarningSent                                       bool
	AbnormalStateNotified                             bool
	NextCheck                                         time.Time
}

func captureReleaseTarget(plan MacPlan, status AWSStatus) (*webReleaseTarget, error) {
	key, err := macEIPKey(status.CallerIdentity, plan)
	if err != nil {
		return nil, err
	}
	if status.ElasticIP.AllocationID != key.AllocationID || len(status.Hosts) > 1 || len(status.Instances) > 1 {
		return nil, errors.New("无法唯一核对固定 EIP 和受管资源")
	}
	target := &webReleaseTarget{Account: key.Account, Region: key.Region, AllocationID: key.AllocationID, Phase: "inspect_resources"}
	if len(status.Hosts) == 1 {
		host := status.Hosts[0]
		if host.HostID == "" || !managedTagsMatch(host.Tags, plan) {
			return nil, errors.New("Host 归属校验失败")
		}
		target.HostID = host.HostID
	}
	if len(status.Instances) == 1 {
		instance := status.Instances[0]
		if instance.InstanceID == "" || target.HostID == "" || instance.HostID != target.HostID || !managedTagsMatch(instance.Tags, plan) {
			return nil, errors.New("EC2 归属校验失败")
		}
		target.InstanceID = instance.InstanceID
	}
	ip := status.ElasticIP
	if (ip.AssociationID != "" || ip.InstanceID != "") && (target.InstanceID == "" || ip.InstanceID != target.InstanceID || ip.AssociationID == "") {
		return nil, errors.New("固定 EIP 关联与受管实例不符")
	}
	return target, nil
}

// Each scan performs at most one AWS mutation, never sleeping under the EIP lock.
func (s AWSService) advanceRelease(ctx context.Context, profile Profile, target *webReleaseTarget, checkpoint func() error) (string, error) {
	plan, err := s.Plan(profile)
	if err != nil {
		return target.Phase, err
	}
	client, err := s.client(ctx, plan)
	if err != nil {
		return target.Phase, err
	}
	guard, err := s.acquireMacEIP(ctx, client, plan)
	if err != nil {
		return target.Phase, err
	}
	if guard == nil {
		return target.Phase, errors.New("缺少固定 EIP 锁")
	}
	defer guard.close()
	state, status, err := reconcileMacEIP(ctx, client, plan, guard)
	if err != nil {
		return target.Phase, err
	}
	active := filterTerminalAWSStatus(status)
	current, err := captureReleaseTarget(plan, active)
	if err != nil {
		return target.Phase, err
	}
	if current.Account != target.Account || current.Region != target.Region || current.AllocationID != target.AllocationID ||
		(current.HostID != "" && current.HostID != target.HostID) || (current.InstanceID != "" && current.InstanceID != target.InstanceID) {
		return target.Phase, errors.New("释放目标已变化，停止操作")
	}
	if current.HostID == "" {
		if state != (awsEIPOccupancy{}) || !autoReleaseResourcesClean(active) {
			return "verify_release", errors.New("资源清理尚未确认")
		}
		return "complete", nil
	}
	if !state.Releasing {
		state.Releasing = true
		if err := guard.save(ctx, state); err != nil {
			return "lock_eip", err
		}
	}
	if current.InstanceID != "" {
		if active.ElasticIP.AssociationID != "" {
			return "disassociate_eip", client.DisassociateElasticIP(ctx, active.ElasticIP.AssociationID)
		}
		if active.Instances[0].State != "shutting-down" && target.Phase != "wait_instance_termination" {
			if err := client.TerminateInstance(ctx, current.InstanceID); err != nil {
				return "terminate_instance", err
			}
		}
		return "wait_instance_termination", nil
	}
	host := active.Hosts[0]
	target.HostState = host.State
	if target.Phase == "verify_release" {
		return target.Phase, nil
	}
	if target.Phase == "wait_instance_termination" || !canRequestHostRelease(host, target.PendingAttempted, time.Now()) {
		return "wait_host_release", nil
	}
	if host.State == "pending" {
		// Persist before the call: a crash with an ambiguous AWS response must not replay it.
		target.PendingAttempted = true
		if err := checkpoint(); err != nil {
			return "wait_host_release", err
		}
	}
	if err := s.requestHostRelease(ctx, client, host); err != nil {
		if hostReleaseTransitionInProgress(host, err) {
			return "wait_host_release", nil
		}
		return "release_host", err
	}
	if ledger, ok := guard.(macCostLedger); ok {
		if err := ledger.closeMacCost(ctx, host.HostID, time.Now()); err != nil {
			s.progress("Mac cost close failed for host %s", host.HostID)
		}
	}
	return "verify_release", nil
}
