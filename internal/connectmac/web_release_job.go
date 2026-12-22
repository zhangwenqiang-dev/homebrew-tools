package connectmac

import (
	"context"
	"fmt"
	"os"
	"time"
)

const automaticReleaseSource = "auto-release"

func (a App) queueAutoRelease(ctx context.Context, profile Profile) (job Job, err error) {
	err = a.JobManager.WithProfileOperation(profile.Name, func() error {
		var e error
		job, e = a.queueWebRelease(ctx, profile, Job{Type: "aws-destroy", Profile: profile.Name, Source: automaticReleaseSource, LifecycleState: JobLifecyclePending})
		return e
	})
	return
}

// The caller holds the profile operation lock. PID zero denotes a job driven
// by the lifecycle worker, with no child process to lose on service restart.
func (a App) queueWebRelease(ctx context.Context, profile Profile, seed Job) (Job, error) {
	jobs, err := a.JobManager.List()
	if err != nil {
		return Job{}, err
	}
	for _, existing := range jobs {
		if existing.Profile == profile.Name && existing.Type == "aws-destroy" && jobBlocksUniqueCreation(existing) && !deferredDestroyAllowsRetry(existing) {
			return existing, nil
		}
	}
	if a.AWSService.LockAWSEIP == nil {
		return Job{}, fmt.Errorf("手动释放需要共享 EIP 锁")
	}
	plan, status, err := a.AWSService.StatusWithOptions(ctx, profile, AWSStatusOptions{})
	if err != nil {
		return Job{}, err
	}
	seed.ReleaseTarget, err = captureReleaseTarget(plan, status)
	if err != nil {
		return Job{}, err
	}
	if seed.Source == automaticReleaseSource {
		r, ok, err := a.MemberStore.ReleaseReminder(profile.Name)
		if err != nil {
			return Job{}, err
		}
		if !ok || !r.AutoReleaseEnabled || r.Status != ReleaseReminderStatusDueNotified || r.AutoReleaseState != ReleaseReminderAutoReleaseStateRunning || normalizeEmail(r.AppleEmail) != normalizeEmail(plan.AccountEmail) {
			return Job{}, errAutoReleaseCycleChanged
		}
		if err := validateAutoReleaseOwnership(r, profile, status); err != nil {
			return Job{}, TerminalAutoReleaseError(err)
		}
		// A legacy worker may have already tried this same Host while pending.
		if previous, found := latestDestroyJobForCompletionChecks(jobs, r); found && previous.Status == JobStatusDeferred && previous.ErrorCode == "host_transition" && r.HostID != "" && r.HostID == seed.ReleaseTarget.HostID {
			seed.ReleaseTarget.PendingAttempted = true
			seed.ReleaseTarget.WaitingSince = previous.FinishedAt
		}
	}
	seed.Status = JobStatusRunning
	seed.AppleEmail = plan.AccountEmail
	job, err := a.JobManager.createUniqueLocked(seed)
	if err != nil {
		return Job{}, err
	}
	if err = a.recordWebAWSJobPhase(job, "requested", "success", ""); err == nil {
		err = appendReleaseLog(job, "inspect_resources", nil)
	}
	if err != nil {
		_, saveErr := a.JobManager.Update(job.ID, func(j Job) (Job, error) {
			j.Status = JobStatusFailed
			j.LastError = err.Error()
			j.FinishedAt = time.Now()
			return j, nil
		})
		if saveErr != nil {
			return Job{}, saveErr
		}
		return Job{}, err
	}
	_ = a.recordWebAWSJobPhase(job, "started", "success", "")
	return job, nil
}

func appendReleaseLog(job Job, phase string, cause error) error {
	f, err := os.OpenFile(job.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "aws_release phase=%s time=%s host=%s instance=%s\n", phase, time.Now().Format(time.RFC3339), job.ReleaseTarget.HostID, job.ReleaseTarget.InstanceID)
	if phase == "complete" && err == nil {
		_, err = fmt.Fprintf(f, "Compute release: complete (EC2: 0, Dedicated Hosts: 0)\nElastic IP retained: true allocation=%s\n", job.ReleaseTarget.AllocationID)
	}
	if cause != nil && err == nil {
		_, err = fmt.Fprintln(f, cause)
	}
	return err
}

func (a App) scanWebRelease(ctx context.Context, configPath string, job Job) error {
	profile, err := a.resolveWebAWSLifecycleProfile(configPath, job)
	if err != nil {
		return a.recordWebAWSLifecycleRetry(job.ID, err)
	}
	checkpoint := func() error {
		_, err := a.JobManager.Update(job.ID, func(j Job) (Job, error) {
			j.ReleaseTarget.PendingAttempted = true
			return j, nil
		})
		return err
	}
	phase, cause := a.AWSService.advanceRelease(ctx, profile, job.ReleaseTarget, checkpoint)
	if err := appendReleaseLog(job, phase, cause); err != nil {
		return err
	}
	if cause != nil && autoReleaseErrorCategoryOf(classifyAWSAutoReleaseError(cause)) == autoReleaseErrorRecoverable {
		return a.recordWebAWSLifecycleRetry(job.ID, cause)
	}
	updated, err := a.JobManager.Update(job.ID, func(j Job) (Job, error) {
		*j.ReleaseTarget = *job.ReleaseTarget
		j.ReleaseTarget.Phase = phase
		j.LifecycleError = ""
		j.LifecycleState = JobLifecyclePending
		if cause != nil {
			j.Status = JobStatusFailed
			j.LastError = cause.Error()
			j.FinishedAt = time.Now()
		} else if phase == "complete" {
			j.Status = JobStatusSuccess
			j.ReleaseEvidenceRecorded = true
			j.FinishedAt = time.Now()
		} else if phase == "verify_release" && j.ReleaseTarget.HostID != "" {
			j.ReleasedHosts = []string{j.ReleaseTarget.HostID}
		}
		return j, nil
	})
	if err != nil || updated.Status == JobStatusRunning {
		return err
	}
	return a.reconcileWebAWSLifecycleJobLocked(ctx, configPath, updated)
}
