package connectmac

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

var (
	errManagedProfileAWSInUse = errors.New("Mac 资源仍在使用或释放未收尾，不能修改 Profile 名称或 AWS 归属配置")
	errManagedProfileAWSCheck = errors.New("无法确认原 AWS 资源已清理，请稍后重试")
)

func managedProfileBindingChanged(original, updated Profile) bool {
	old, next := original.AWS, updated.AWS
	resourceName := func(config AWSConfig) string {
		if config.ResourceName != "" {
			return config.ResourceName
		}
		return MacResourceName(config.AccountEmail)
	}
	return original.Name != updated.Name || original.Host != updated.Host ||
		old.Profile != next.Profile || old.Region != next.Region || old.AccountEmail != next.AccountEmail ||
		old.ElasticIPAllocationID != next.ElasticIPAllocationID || old.ElasticIPPublicIP != next.ElasticIPPublicIP ||
		old.ElasticIPOwnerTag != next.ElasticIPOwnerTag || resourceName(old) != resourceName(next) ||
		old.KeyName != next.KeyName || old.SecurityGroupID != next.SecurityGroupID ||
		old.SubnetID != next.SubnetID || !maps.Equal(old.SubnetsByAZ, next.SubnetsByAZ) ||
		old.AMI != next.AMI || old.AllowIntelFallback != next.AllowIntelFallback ||
		!sameManagedAWSChoices(old.AvailabilityZoneIDs, next.AvailabilityZoneIDs) ||
		!sameManagedAWSChoices(old.InstanceTypePriority, next.InstanceTypePriority)
}

func sameManagedAWSChoices(a, b []string) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(slices.Compact(left), slices.Compact(right))
}

func (a App) saveWebManagedProfile(ctx context.Context, profile Profile, identity managedProfileEditIdentity) (ManagedProfile, error) {
	if identity.ID == "" && identity.legacyName == "" {
		return a.MemberStore.SaveManagedProfile(profile, identity, nil)
	}
	operationName := identity.legacyName
	if identity.ID != "" {
		records, err := a.MemberStore.ListManagedProfiles("")
		if err != nil {
			return ManagedProfile{}, err
		}
		index := slices.IndexFunc(records, func(record ManagedProfile) bool { return record.ID == identity.ID })
		if index < 0 {
			return ManagedProfile{}, errManagedProfileMissing
		}
		operationName = records[index].Name
	}
	var record ManagedProfile
	err := a.JobManager.WithProfileOperation(operationName, func() error {
		var err error
		record, err = a.MemberStore.SaveManagedProfile(profile, identity, func(original, updated Profile, data MemberData) (func(), error) {
			if original.Name != operationName {
				return nil, errManagedProfileMissing
			}
			return a.guardManagedProfileBinding(ctx, original, updated, data)
		})
		return err
	})
	return record, err
}

func (a App) guardManagedProfileBinding(ctx context.Context, original, updated Profile, data MemberData) (func(), error) {
	if !managedProfileBindingChanged(original, updated) {
		return nil, nil
	}
	jobs, err := a.JobManager.listRaw()
	if err != nil {
		return nil, fmt.Errorf("%w: 无法读取后台任务", errManagedProfileAWSCheck)
	}
	for _, job := range jobs {
		if job.Profile == original.Name && (job.Type == "aws-open" || job.Type == "aws-destroy") &&
			(job.Status == JobStatusStarting || job.Status == JobStatusRunning || jobBlocksUniqueCreation(job)) {
			return nil, errManagedProfileAWSInUse
		}
	}
	for _, reminder := range data.Reminders {
		if reminder.ProfileName != original.Name || reminder.Status == ReleaseReminderStatusReleased {
			continue
		}
		switch reminder.AutoReleaseState {
		case ReleaseReminderAutoReleaseStateRunning, ReleaseReminderAutoReleaseStateRetrying, ReleaseReminderAutoReleaseStateNotifying:
			return nil, errManagedProfileAWSInUse
		}
		if reminder.AutoReleaseAcceptedAt != "" || reminder.HostID != "" {
			return nil, errManagedProfileAWSInUse
		}
	}
	// A previously incomplete Profile without a fixed EIP cannot launch a managed Mac.
	if original.AWS.ElasticIPAllocationID == "" {
		if original.AWS.Region != "" && original.Host != "" {
			return nil, fmt.Errorf("%w: 原配置缺少固定 EIP", errManagedProfileAWSCheck)
		}
		return nil, nil
	}
	if strings.TrimSpace(original.AWS.Region) == "" {
		return nil, fmt.Errorf("%w: 原配置缺少 Region", errManagedProfileAWSCheck)
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	service := a.withAWSEIPOccupancy().AWSService
	plan, err := service.Plan(original)
	if err != nil {
		return nil, errManagedProfileAWSCheck
	}
	client, err := service.client(ctx, plan)
	if err != nil {
		return nil, errManagedProfileAWSCheck
	}
	guard, err := service.acquireMacEIP(ctx, client, plan)
	if err != nil {
		return nil, errManagedProfileAWSCheck
	}
	keepLock := false
	if guard != nil {
		defer func() {
			if !keepLock {
				guard.close()
			}
		}()
	}
	var occupancy awsEIPOccupancy
	if guard != nil {
		occupancy, err = guard.load(ctx)
		if err != nil {
			return nil, errManagedProfileAWSCheck
		}
	}
	if occupancy.Releasing || occupancy.AllocationToken != "" {
		return nil, errManagedProfileAWSInUse
	}
	status, err := client.DescribeStatus(ctx, plan)
	if err != nil {
		return nil, errManagedProfileAWSCheck
	}
	if managedAWSResourcesPresent(status) {
		return nil, errManagedProfileAWSInUse
	}
	_, status, err = readMacEIPState(ctx, client, plan, occupancy, status)
	if err != nil {
		// An uncertain or conflicting EIP/host association must not be rebound.
		return nil, errManagedProfileAWSCheck
	}
	if managedAWSResourcesPresent(status) {
		return nil, errManagedProfileAWSInUse
	}
	if guard != nil {
		keepLock = true
		return guard.close, nil
	}
	return nil, nil
}

func managedAWSResourcesPresent(status AWSStatus) bool {
	active := filterTerminalAWSStatus(status)
	return len(active.Hosts) != 0 || len(active.Instances) != 0 ||
		status.ElasticIP.AssociationID != "" || status.ElasticIP.InstanceID != ""
}
