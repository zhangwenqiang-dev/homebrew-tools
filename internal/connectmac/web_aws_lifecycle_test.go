package connectmac

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebAWSLifecycleStateTransitions(t *testing.T) {
	ready := AWSStatus{
		Hosts: []DedicatedHostStatus{{
			HostID:       "h-1",
			State:        "available",
			InstanceType: "mac2-m2.metal",
			CreatedAt:    "2026-07-16T01:00:00Z",
		}},
		Instances: []InstanceStatus{{
			InstanceID:          "i-1",
			State:               "running",
			SystemStatus:        "ok",
			InstanceStatusCheck: "ok",
			EBSStatus:           "ok",
		}},
		ElasticIP: ElasticIP{InstanceID: "i-1"},
	}
	resources := AWSStatus{
		Hosts:     []DedicatedHostStatus{{HostID: "h-1", State: "pending"}},
		Instances: []InstanceStatus{{InstanceID: "i-1", State: "stopping"}},
		ElasticIP: ElasticIP{AllocationID: "eipalloc-1", InstanceID: "i-1"},
	}
	stopped := AWSStatus{ElasticIP: ElasticIP{AllocationID: "eipalloc-1", PublicIP: "203.0.113.10"}}

	tests := []struct {
		name             string
		command          string
		jobStatus        JobStatus
		awsStatus        AWSStatus
		seedOwner        bool
		seedReminder     bool
		wantState        JobLifecycleState
		wantOwner        string
		wantReleased     bool
		wantNotify       string
		wantArchitecture string
	}{
		{name: "open running remains pending", command: "open", jobStatus: JobStatusRunning, wantState: JobLifecyclePending},
		{name: "open success waits for ready", command: "open", jobStatus: JobStatusSuccess, awsStatus: resources, wantState: JobLifecycleWaiting},
		{name: "open success ready finalizes", command: "open", jobStatus: JobStatusSuccess, awsStatus: ready, wantState: JobLifecycleFinalized, wantOwner: "owner@example.com", wantNotify: "open", wantArchitecture: "arm64"},
		{name: "failed open fails without success notification", command: "open", jobStatus: JobStatusFailed, wantState: JobLifecycleFailed},
		{name: "interrupted open fails without success notification", command: "open", jobStatus: JobStatusInterrupted, wantState: JobLifecycleFailed},
		{name: "destroy success waits for resources", command: "destroy", jobStatus: JobStatusSuccess, awsStatus: resources, seedOwner: true, seedReminder: true, wantState: JobLifecycleWaiting, wantOwner: "owner@example.com"},
		{name: "destroy deferred waits for resources", command: "destroy", jobStatus: JobStatusDeferred, awsStatus: resources, seedOwner: true, seedReminder: true, wantState: JobLifecycleWaiting, wantOwner: "owner@example.com"},
		{name: "destroy stopped finalizes", command: "destroy", jobStatus: JobStatusSuccess, awsStatus: stopped, seedOwner: true, seedReminder: true, wantState: JobLifecycleFinalized, wantReleased: true, wantNotify: "release"},
		{name: "destroy deferred stopped finalizes", command: "destroy", jobStatus: JobStatusDeferred, awsStatus: stopped, seedOwner: true, seedReminder: true, wantState: JobLifecycleFinalized, wantReleased: true, wantNotify: "release"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, configPath := newWebAWSLifecycleTestApp(t)
			if tt.seedOwner {
				seedWebAWSLifecycleOwner(t, &app)
			}
			if tt.seedReminder {
				seedWebAWSLifecycleReminder(t, &app)
			}
			app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
				return &fakeAWSClient{status: tt.awsStatus}, nil
			}
			var notifications []string
			app.WebAWSLifecycleNotifier = func(event string, _ ReleaseReminder, _, _ string) error {
				notifications = append(notifications, event)
				return nil
			}
			job := createWebAWSLifecycleJob(t, &app, tt.command, tt.jobStatus)

			if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
				t.Fatalf("reconcile lifecycle: %v", err)
			}
			got, err := app.JobManager.Load(job.ID)
			if err != nil {
				t.Fatalf("load job: %v", err)
			}
			if got.LifecycleState != tt.wantState {
				t.Fatalf("lifecycle state = %q, want %q; job=%+v", got.LifecycleState, tt.wantState, got)
			}
			owner, ownerOK, err := app.MemberStore.ProfileOwner("xcode-vnc")
			if err != nil {
				t.Fatalf("profile owner: %v", err)
			}
			if tt.wantOwner == "" {
				if ownerOK {
					t.Fatalf("unexpected owner: %+v", owner)
				}
			} else if !ownerOK || owner.Owner.Email != tt.wantOwner {
				t.Fatalf("owner = %+v ok=%t, want %q", owner, ownerOK, tt.wantOwner)
			}
			reminder, reminderOK, err := app.MemberStore.ReleaseReminder("xcode-vnc")
			if err != nil {
				t.Fatalf("release reminder: %v", err)
			}
			if tt.wantReleased && (!reminderOK || reminder.Status != ReleaseReminderStatusReleased) {
				t.Fatalf("reminder = %+v ok=%t, want released", reminder, reminderOK)
			}
			if tt.wantArchitecture != "" && (!reminderOK || reminder.HostArchitecture != tt.wantArchitecture) {
				t.Fatalf("reminder architecture = %q ok=%t, want %q", reminder.HostArchitecture, reminderOK, tt.wantArchitecture)
			}
			if tt.wantNotify == "" {
				if len(notifications) != 0 {
					t.Fatalf("notifications = %+v, want none", notifications)
				}
			} else if len(notifications) != 1 || notifications[0] != tt.wantNotify {
				t.Fatalf("notifications = %+v, want [%s]", notifications, tt.wantNotify)
			}
		})
	}
}

func TestWebAWSLifecycleRepeatedScanIsIdempotent(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: AWSStatus{
			Hosts: []DedicatedHostStatus{{HostID: "h-1", State: "available", CreatedAt: "2026-07-16T01:00:00Z"}},
			Instances: []InstanceStatus{{
				InstanceID: "i-1", State: "running", SystemStatus: "ok", InstanceStatusCheck: "ok",
			}},
			ElasticIP: ElasticIP{InstanceID: "i-1"},
		}}, nil
	}
	notifications := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		notifications++
		return nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	firstReminder, ok, err := app.MemberStore.ReleaseReminder("xcode-vnc")
	if err != nil || !ok {
		t.Fatalf("first reminder: %+v ok=%t err=%v", firstReminder, ok, err)
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	secondReminder, ok, err := app.MemberStore.ReleaseReminder("xcode-vnc")
	if err != nil || !ok {
		t.Fatalf("second reminder: %+v ok=%t err=%v", secondReminder, ok, err)
	}
	got, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load job: %v", err)
	}
	if notifications != 1 {
		t.Fatalf("notifications = %d, want 1", notifications)
	}
	if got.LifecycleState != JobLifecycleFinalized || got.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("job not finalized/notified: %+v", got)
	}
	if firstReminder.CreatedAt != secondReminder.CreatedAt || firstReminder.ReleaseDueAt != secondReminder.ReleaseDueAt {
		t.Fatalf("reminder changed across repeated scan: first=%+v second=%+v", firstReminder, secondReminder)
	}
	events, err := app.MemberStore.RecentEvents("user@example.com", 20)
	if err != nil {
		t.Fatalf("recent events: %v", err)
	}
	readyEvents := 0
	for _, event := range events {
		if event.Action != "aws.open.ready" {
			continue
		}
		readyEvents++
		if event.RequestID != job.RequestID || event.JobID != job.ID ||
			event.MemberEmail != job.ActorEmail || event.DurationMS <= 0 {
			t.Fatalf("ready event correlation = %+v, job = %+v", event, job)
		}
	}
	if readyEvents != 1 {
		t.Fatalf("ready events = %d, events = %+v", readyEvents, events)
	}
}

func TestFinalizeWebAWSOpenEnablesAutomaticReleaseForNewReminder(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	hostCreatedAt := time.Date(2026, 7, 16, 1, 0, 0, 0, time.UTC)
	status := readyWebAWSLifecycleStatus()
	status.Hosts[0].CreatedAt = hostCreatedAt.Format(time.RFC3339)

	reminder, err := app.finalizeWebAWSOpen(profile, "owner@example.com", status)
	if err != nil {
		t.Fatalf("finalize open: %v", err)
	}
	wantDueAt := hostCreatedAt.Add(24 * time.Hour)
	if !reminder.AutoReleaseEnabled ||
		reminder.ReleaseDueAt != wantDueAt.Format(time.RFC3339) ||
		reminder.AutoReleaseAt != wantDueAt.Add(AutoReleaseGracePeriod).Format(time.RFC3339) ||
		reminder.AutoReleaseState != ReleaseReminderAutoReleaseStateScheduled {
		t.Fatalf("new reminder automatic release = %+v", reminder)
	}
}

type racingCreateReminderRepository struct {
	MemberRepository
	winner ReleaseReminder
}

func (r *racingCreateReminderRepository) CreateReleaseReminderIfAbsent(reminder ReleaseReminder) (ReleaseReminder, bool, error) {
	if _, err := r.MemberRepository.UpsertReleaseReminder(r.winner); err != nil {
		return ReleaseReminder{}, false, err
	}
	return r.MemberRepository.CreateReleaseReminderIfAbsent(reminder)
}

type failOncePersistOwnerRepository struct {
	MemberRepository
	failed bool
}

type postCASOwnerRaceRepository struct {
	MemberRepository
	winner      ReleaseReminder
	winnerEmail string
	appleEmail  string
}

type postCASDestroyRaceRepository struct {
	MemberRepository
}

func (r *postCASDestroyRaceRepository) PersistReleaseReminderOwner(cycle ReleaseReminderCycle, appleEmail, memberEmail string) (PublicProfileOwner, error) {
	current, ok, err := r.MemberRepository.ReleaseReminder(cycle.ProfileName)
	if err != nil {
		return PublicProfileOwner{}, err
	}
	if !ok {
		return PublicProfileOwner{}, ErrReleaseReminderCycleChanged
	}
	current.Status = ReleaseReminderStatusReleased
	current.ReleasedAt = "2026-07-16T02:00:00Z"
	if _, err := r.MemberRepository.UpsertReleaseReminder(current); err != nil {
		return PublicProfileOwner{}, err
	}
	if err := r.MemberRepository.ClearProfileOwner(cycle.ProfileName); err != nil {
		return PublicProfileOwner{}, err
	}
	return r.MemberRepository.PersistReleaseReminderOwner(cycle, appleEmail, memberEmail)
}

func (r *postCASOwnerRaceRepository) PersistReleaseReminderOwner(cycle ReleaseReminderCycle, appleEmail, memberEmail string) (PublicProfileOwner, error) {
	winner, err := r.MemberRepository.UpsertReleaseReminder(r.winner)
	if err != nil {
		return PublicProfileOwner{}, err
	}
	if _, err := r.MemberRepository.PersistReleaseReminderOwner(releaseReminderOwnerCycle(winner), r.appleEmail, r.winnerEmail); err != nil {
		return PublicProfileOwner{}, err
	}
	return r.MemberRepository.PersistReleaseReminderOwner(cycle, appleEmail, memberEmail)
}

func (r *failOncePersistOwnerRepository) PersistReleaseReminderOwner(cycle ReleaseReminderCycle, appleEmail, memberEmail string) (PublicProfileOwner, error) {
	if !r.failed {
		r.failed = true
		return PublicProfileOwner{}, errors.New("persist owner failed")
	}
	return r.MemberRepository.PersistReleaseReminderOwner(cycle, appleEmail, memberEmail)
}

func TestFinalizeWebAWSOpenAbortsWhenConcurrentReminderWins(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	if _, err := app.MemberStore.AddMember("Old Owner", "old-owner@example.com", "operator"); err != nil {
		t.Fatalf("add old owner: %v", err)
	}
	if _, err := app.MemberStore.AssignMember("user@example.com", "old-owner@example.com", "owner"); err != nil {
		t.Fatalf("assign old owner: %v", err)
	}
	if _, err := app.MemberStore.SetProfileOwner("xcode-vnc", "old-owner@example.com"); err != nil {
		t.Fatalf("set old owner: %v", err)
	}
	winner := ReleaseReminder{ProfileName: "xcode-vnc", HostID: "h-winner", Status: ReleaseReminderStatusDueNotified, AutoReleaseEnabled: false, AutoReleaseAttempts: 5, AutoReleaseState: ReleaseReminderAutoReleaseStateFailed}
	app.MemberStore = &racingCreateReminderRepository{MemberRepository: app.MemberStore, winner: winner}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	_, err = app.finalizeWebAWSOpen(profile, "owner@example.com", readyWebAWSLifecycleStatus())
	if !errors.Is(err, ErrReleaseReminderCycleChanged) {
		t.Fatalf("finalize error = %v", err)
	}
	got, ok, lookupErr := app.MemberStore.ReleaseReminder(profile.Name)
	if lookupErr != nil || !ok || got.HostID != winner.HostID || got.AutoReleaseEnabled || got.AutoReleaseAttempts != winner.AutoReleaseAttempts {
		t.Fatalf("winning reminder changed: got=%+v ok=%t err=%v", got, ok, lookupErr)
	}
	owner, ok, lookupErr := app.MemberStore.ProfileOwner(profile.Name)
	if lookupErr != nil || !ok || owner.Owner.Email != "old-owner@example.com" {
		t.Fatalf("profile owner changed: got=%+v ok=%t err=%v", owner, ok, lookupErr)
	}
	members, lookupErr := app.MemberStore.MembersForApple(profile.AWS.AccountEmail)
	if lookupErr != nil {
		t.Fatalf("members for apple: %v", lookupErr)
	}
	for _, member := range members {
		if member.Email == "owner@example.com" {
			t.Fatalf("losing owner was assigned: %+v", members)
		}
	}
}

func TestWebAWSLifecycleRetriesOwnerPersistenceAfterReminderSuccess(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.MemberStore = &failOncePersistOwnerRepository{MemberRepository: app.MemberStore}
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	notifications := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		notifications++
		return nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err == nil || !strings.Contains(err.Error(), "persist owner failed") {
		t.Fatalf("first reconcile error = %v", err)
	}
	if reminder, ok, err := app.MemberStore.ReleaseReminder("xcode-vnc"); err != nil || !ok || reminder.HostID != "h-1" {
		t.Fatalf("reminder after failed owner persistence: got=%+v ok=%t err=%v", reminder, ok, err)
	}
	if _, ok, err := app.MemberStore.ProfileOwner("xcode-vnc"); err != nil || ok {
		t.Fatalf("profile owner after failed persistence: ok=%t err=%v", ok, err)
	}
	if notifications != 0 {
		t.Fatalf("notifications after failed persistence = %d", notifications)
	}

	if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	owner, ok, err := app.MemberStore.ProfileOwner("xcode-vnc")
	if err != nil || !ok || owner.Owner.Email != "owner@example.com" {
		t.Fatalf("profile owner after retry: got=%+v ok=%t err=%v", owner, ok, err)
	}
	members, err := app.MemberStore.MembersForApple("user@example.com")
	if err != nil || len(members) != 1 || members[0].Email != "owner@example.com" {
		t.Fatalf("assignment after retry: got=%+v err=%v", members, err)
	}
	if notifications != 1 {
		t.Fatalf("notifications after retry = %d, want 1", notifications)
	}
}

func TestFinalizeWebAWSOpenRejectsStalePostCASOwnerPersistence(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	if _, err := app.MemberStore.AddMember("Winner", "winner@example.com", "operator"); err != nil {
		t.Fatalf("add winner: %v", err)
	}
	winner := ReleaseReminder{
		ProfileName: "xcode-vnc", AppleEmail: "user@example.com", HostID: "h-newer", OwnerEmail: "winner@example.com", OwnerName: "Winner",
		Status: ReleaseReminderStatusActive, AutoReleaseEnabled: true, AutoReleaseAt: "2026-07-18T01:10:00Z", AutoReleaseState: ReleaseReminderAutoReleaseStateScheduled,
	}
	app.MemberStore = &postCASOwnerRaceRepository{MemberRepository: app.MemberStore, winner: winner, winnerEmail: "winner@example.com", appleEmail: "user@example.com"}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	if _, err := app.finalizeWebAWSOpen(profile, "owner@example.com", readyWebAWSLifecycleStatus()); !errors.Is(err, ErrReleaseReminderCycleChanged) {
		t.Fatalf("finalize error = %v", err)
	}
	owner, ok, err := app.MemberStore.ProfileOwner(profile.Name)
	if err != nil || !ok || owner.Owner.Email != "winner@example.com" {
		t.Fatalf("newer owner changed: got=%+v ok=%t err=%v", owner, ok, err)
	}
	members, err := app.MemberStore.MembersForApple(profile.AWS.AccountEmail)
	if err != nil {
		t.Fatalf("members for apple: %v", err)
	}
	for _, member := range members {
		if member.Email == "owner@example.com" {
			t.Fatalf("stale owner assigned: %+v", members)
		}
	}
}

func TestFinalizeWebAWSOpenRejectsOwnerPersistenceAfterConcurrentDestroy(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.MemberStore = &postCASDestroyRaceRepository{MemberRepository: app.MemberStore}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	if _, err := app.finalizeWebAWSOpen(profile, "owner@example.com", readyWebAWSLifecycleStatus()); !errors.Is(err, ErrReleaseReminderCycleChanged) {
		t.Fatalf("finalize error = %v", err)
	}
	reminder, ok, err := app.MemberStore.ReleaseReminder(profile.Name)
	if err != nil || !ok || reminder.Status != ReleaseReminderStatusReleased || reminder.ReleasedAt == "" {
		t.Fatalf("released reminder changed: got=%+v ok=%t err=%v", reminder, ok, err)
	}
	if owner, ok, err := app.MemberStore.ProfileOwner(profile.Name); err != nil || ok {
		t.Fatalf("owner recreated after destroy: got=%+v ok=%t err=%v", owner, ok, err)
	}
	if members, err := app.MemberStore.MembersForApple(profile.AWS.AccountEmail); err != nil || len(members) != 0 {
		t.Fatalf("assignment recreated after destroy: got=%+v err=%v", members, err)
	}
}

func TestFinalizeWebAWSOpenEnablesAutomaticReleaseForReplacementReminder(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	if _, err := app.MemberStore.UpsertReleaseReminder(ReleaseReminder{
		ProfileName: "xcode-vnc", AppleEmail: "user@example.com", HostID: "h-old",
		HostCreatedAt: "2026-07-14T01:00:00Z", ReleaseDueAt: "2026-07-15T01:00:00Z",
		Status: ReleaseReminderStatusReleased,
	}); err != nil {
		t.Fatalf("seed released reminder: %v", err)
	}

	reminder, err := app.finalizeWebAWSOpen(profile, "owner@example.com", readyWebAWSLifecycleStatus())
	if err != nil {
		t.Fatalf("finalize open: %v", err)
	}
	if reminder.HostID != "h-1" || !reminder.AutoReleaseEnabled ||
		reminder.AutoReleaseAt != "2026-07-17T01:10:00Z" ||
		reminder.AutoReleaseState != ReleaseReminderAutoReleaseStateScheduled {
		t.Fatalf("replacement reminder automatic release = %+v", reminder)
	}
}

func TestFinalizeWebAWSOpenPreservesExistingDisabledAutomaticRelease(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	if _, err := app.MemberStore.AddMember("New Owner", "new-owner@example.com", "operator"); err != nil {
		t.Fatalf("add new owner: %v", err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile, _ := cfg.Profile("xcode-vnc")
	seed := ReleaseReminder{
		ProfileName: "xcode-vnc", AppleEmail: "user@example.com", HostID: "h-1",
		HostCreatedAt: "2026-07-16T01:00:00Z", ReleaseDueAt: "2026-07-17T01:00:00Z",
		OwnerEmail: "old-owner@example.com", OwnerName: "Old Owner", Status: ReleaseReminderStatusActive,
		AutoReleaseEnabled: false, AutoReleaseAt: "2026-07-17T01:10:00Z",
		AutoReleaseStartedAt: "2026-07-17T01:11:00Z", AutoReleaseLastAttemptAt: "2026-07-17T01:12:00Z",
		AutoReleaseAcceptedAt: "2026-07-17T01:13:00Z", AutoReleaseStalledNotifyClaimedAt: "2026-07-17T01:14:00Z",
		AutoReleaseStalledNotifiedAt: "2026-07-17T01:15:00Z", AutoReleaseNotifiedAt: "2026-07-17T01:16:00Z",
		AutoReleaseAttempts: 3, AutoReleaseLastError: "kept", AutoReleaseState: ReleaseReminderAutoReleaseStateFailed,
	}
	if _, err := app.MemberStore.UpsertReleaseReminder(seed); err != nil {
		t.Fatalf("seed reminder: %v", err)
	}

	got, err := app.finalizeWebAWSOpen(profile, "new-owner@example.com", readyWebAWSLifecycleStatus())
	if err != nil {
		t.Fatalf("finalize open: %v", err)
	}
	assertReleaseReminderAutoHistoryPreserved(t, got, seed)
	if got.OwnerEmail != "new-owner@example.com" || got.OwnerName != "New Owner" {
		t.Fatalf("updated reminder owner = %+v", got)
	}
}

func assertReleaseReminderAutoHistoryPreserved(t *testing.T, got, want ReleaseReminder) {
	t.Helper()
	if got.AutoReleaseEnabled != want.AutoReleaseEnabled ||
		got.ReleaseDueAt != want.ReleaseDueAt || got.AutoReleaseAt != want.AutoReleaseAt ||
		got.AutoReleaseStartedAt != want.AutoReleaseStartedAt || got.AutoReleaseLastAttemptAt != want.AutoReleaseLastAttemptAt ||
		got.AutoReleaseAttempts != want.AutoReleaseAttempts || got.AutoReleaseLastError != want.AutoReleaseLastError ||
		got.AutoReleaseState != want.AutoReleaseState {
		t.Fatalf("existing reminder automatic release changed: got=%+v want=%+v", got, want)
	}
	if got.AutoReleaseAcceptedAt != "" || got.AutoReleaseStalledNotifyClaimedAt != "" ||
		got.AutoReleaseStalledNotifiedAt != "" || got.AutoReleaseNotifiedAt != "" {
		t.Fatalf("existing reminder cycle markers were not reset: got=%+v", got)
	}
}

func TestNewActiveReleaseReminderFallsBackWhenHostCreatedAtIsInvalid(t *testing.T) {
	fallback := time.Date(2026, 7, 16, 2, 3, 4, 0, time.UTC)
	reminder := newActiveReleaseReminder(
		"xcode-vnc", "user@example.com", "h-1", "arm64", "invalid",
		"owner@example.com", "Owner", fallback,
	)
	wantDueAt := fallback.Add(24 * time.Hour)
	if reminder.HostCreatedAt != fallback.Format(time.RFC3339) ||
		reminder.ReleaseDueAt != wantDueAt.Format(time.RFC3339) ||
		reminder.AutoReleaseAt != wantDueAt.Add(AutoReleaseGracePeriod).Format(time.RFC3339) {
		t.Fatalf("fallback reminder = %+v", reminder)
	}
}

func TestWebAWSLifecycleFailedEventIsRecordedExactlyOnce(t *testing.T) {
	for _, status := range []JobStatus{JobStatusFailed, JobStatusInterrupted} {
		t.Run(string(status), func(t *testing.T) {
			app, configPath := newWebAWSLifecycleTestApp(t)
			job := createWebAWSLifecycleJob(t, &app, "destroy", status)
			if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
				current.LastError = "AccessDenied: not authorized"
				return current, nil
			}); err != nil {
				t.Fatalf("update job failure: %v", err)
			}
			for range 2 {
				if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
					t.Fatalf("reconcile failed lifecycle: %v", err)
				}
			}
			events, err := app.MemberStore.RecentEvents("user@example.com", 20)
			if err != nil {
				t.Fatalf("recent events: %v", err)
			}
			failed := 0
			for _, event := range events {
				if event.Action == "aws.release.failed" {
					failed++
					if event.JobID != job.ID || event.RequestID != job.RequestID ||
						event.ErrorCode != "aws_permission_denied" {
						t.Fatalf("failed event = %+v, job = %+v", event, job)
					}
				}
			}
			if failed != 1 {
				t.Fatalf("failed events = %d, events = %+v", failed, events)
			}
		})
	}
}

func TestWebAWSLifecycleFailedEventPrefersPersistedJobErrorCode(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusFailed)
	if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
		current.ErrorCode = "host_transition"
		current.LastError = "AccessDenied: not authorized"
		return current, nil
	}); err != nil {
		t.Fatalf("update failed job: %v", err)
	}
	if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
		t.Fatalf("reconcile failed lifecycle: %v", err)
	}
	events, err := app.MemberStore.RecentEvents("user@example.com", 20)
	if err != nil {
		t.Fatalf("recent events: %v", err)
	}
	for _, event := range events {
		if event.Action == "aws.open.failed" {
			if event.ErrorCode != "host_transition" {
				t.Fatalf("terminal error code = %q, want persisted job code; event=%+v", event.ErrorCode, event)
			}
			return
		}
	}
	t.Fatalf("missing aws.open.failed event: %+v", events)
}

func TestWebAWSLifecycleReleaseStoppedRecordsRetainedEIPOnce(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error { return nil }
	seedWebAWSLifecycleOwner(t, &app)
	seedWebAWSLifecycleReminder(t, &app)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: AWSStatus{
			ElasticIP: ElasticIP{AllocationID: "eipalloc-1", PublicIP: "203.0.113.10"},
		}}, nil
	}
	job := createWebAWSLifecycleJob(t, &app, "destroy", JobStatusSuccess)
	for range 2 {
		if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
			t.Fatalf("reconcile release lifecycle: %v", err)
		}
	}
	events, err := app.MemberStore.RecentEvents("user@example.com", 20)
	if err != nil {
		t.Fatalf("recent events: %v", err)
	}
	stopped := 0
	for _, event := range events {
		if event.Action != "aws.release.stopped" {
			continue
		}
		stopped++
		if event.JobID != job.ID || event.RequestID != job.RequestID ||
			event.Message != "eip_retained=true" || event.Status != "success" {
			t.Fatalf("release stopped event = %+v, job = %+v", event, job)
		}
	}
	if stopped != 1 {
		t.Fatalf("release stopped events = %d, events = %+v", stopped, events)
	}
}

func TestWebAWSLifecycleConcurrentScansClaimNotificationAtMostOnce(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	notifications := 0
	var mu sync.Mutex
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		mu.Lock()
		notifications++
		mu.Unlock()
		once.Do(func() { close(entered) })
		<-release
		return nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	results := make(chan error, 2)
	go func() { results <- app.reconcileWebAWSLifecycles(context.Background(), configPath) }()
	<-entered
	go func() { results <- app.reconcileWebAWSLifecycles(context.Background(), configPath) }()
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent scan: %v", err)
		}
	}
	mu.Lock()
	gotNotifications := notifications
	mu.Unlock()
	if gotNotifications != 1 {
		t.Fatalf("notifications = %d, want exactly 1", gotNotifications)
	}
	got, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load job: %v", err)
	}
	if !got.LifecycleNotifyClaimedAt.IsZero() || got.LifecycleNotifiedAt.IsZero() || got.LifecycleNotifyAttempts != 1 {
		t.Fatalf("notification success state not persisted: %+v", got)
	}
}

func TestWebAWSLifecycleNotificationFailureClearsClaimForRetry(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	app.JobManager.Now = func() time.Time { return now }
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	attempts := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary webhook failure")
		}
		return nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err == nil {
		t.Fatal("first scan should return notification failure")
	}
	failed, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load failed job: %v", err)
	}
	if !failed.LifecycleNotifyClaimedAt.IsZero() || !failed.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("returned failure must clear claim for retry: %+v", failed)
	}
	if failed.LifecycleNotifyNextAttemptAt.IsZero() {
		t.Fatalf("returned failure must persist retry time: %+v", failed)
	}
	now = failed.LifecycleNotifyNextAttemptAt
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("retry scan: %v", err)
	}
	succeeded, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load succeeded job: %v", err)
	}
	if attempts != 2 || succeeded.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("attempts=%d job=%+v, want successful retry", attempts, succeeded)
	}
	events, err := app.MemberStore.QueryEvents(EventQuery{Profile: job.Profile, IncludeSystem: true, Limit: 50})
	if err != nil {
		t.Fatalf("query notification events: %v", err)
	}
	counts := map[string]int{}
	for _, event := range events.Events {
		if event.JobID == job.ID {
			counts[event.Action]++
			if event.RequestID != job.RequestID || event.Source == "" {
				t.Fatalf("notification event missing correlation: %+v", event)
			}
			if strings.HasPrefix(event.Action, "wechat.") && !strings.Contains(event.Message, "notification_event=open") {
				t.Fatalf("notification event missing type: %+v", event)
			}
		}
	}
	for _, action := range []string{"wechat.pending", "wechat.retrying", "wechat.sent"} {
		if counts[action] == 0 {
			t.Fatalf("notification events missing %s: %+v", action, counts)
		}
	}
	if counts["wechat.failed"] != 0 {
		t.Fatalf("transient lifecycle failure recorded final failed event: %+v", counts)
	}
	logCounts := map[string]int{}
	for _, entry := range readTestLogEntries(t, app.LogManager) {
		if entry.JobID != job.ID || !strings.HasPrefix(entry.Action, "wechat.") {
			continue
		}
		logCounts[entry.Action]++
		if entry.RequestID != job.RequestID || entry.Profile != job.Profile || entry.Attempt == 0 {
			t.Fatalf("notification log missing correlation: %+v", entry)
		}
		if entry.Operation != "wechat.notify.open" {
			t.Fatalf("notification log missing type: %+v", entry)
		}
	}
	for _, action := range []string{"wechat.pending", "wechat.retrying", "wechat.sent"} {
		if logCounts[action] == 0 {
			t.Fatalf("notification logs missing %s: %+v", action, logCounts)
		}
	}
	if logCounts["wechat.failed"] != 0 {
		t.Fatalf("transient lifecycle failure recorded final failed log: %+v", logCounts)
	}
}

func TestWebAWSLifecycleNotificationExhaustsAfterPersistedMaximumAttempts(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	app.JobManager.Now = func() time.Time { return now }
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	attempts := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		attempts++
		return errors.New("temporary webhook failure")
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	for attempt := 1; attempt <= webAWSLifecycleNotificationMaxAttempts; attempt++ {
		if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err == nil {
			t.Fatalf("attempt %d should fail", attempt)
		}
		current, err := app.JobManager.Load(job.ID)
		if err != nil {
			t.Fatalf("load attempt %d: %v", attempt, err)
		}
		if current.LifecycleNotifyAttempts != attempt {
			t.Fatalf("persisted attempts = %d, want %d", current.LifecycleNotifyAttempts, attempt)
		}
		if attempt < webAWSLifecycleNotificationMaxAttempts {
			wantNext := now.Add(webAWSLifecycleNotificationBackoff[attempt-1])
			if current.LifecycleNotifyNextAttemptAt != wantNext {
				t.Fatalf("attempt %d next retry = %s, want %s", attempt, current.LifecycleNotifyNextAttemptAt, wantNext)
			}
			if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
				t.Fatalf("attempt %d early scan: %v", attempt, err)
			}
			if attempts != attempt {
				t.Fatalf("attempt %d retried before backoff: webhook attempts=%d", attempt, attempts)
			}
			now = wantNext
		} else if !current.LifecycleNotifyNextAttemptAt.IsZero() {
			t.Fatalf("exhausted notification retained next attempt: %+v", current)
		}
	}
	exhausted, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load exhausted job: %v", err)
	}
	if exhausted.LifecycleNotifyExhaustedAt.IsZero() || exhausted.LifecycleNotifyFailureRecordedAt.IsZero() ||
		!exhausted.LifecycleNotifyClaimedAt.IsZero() || !exhausted.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("exhausted notification state = %+v", exhausted)
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("post-exhaustion scan: %v", err)
	}
	if attempts != webAWSLifecycleNotificationMaxAttempts {
		t.Fatalf("webhook attempts = %d, want %d", attempts, webAWSLifecycleNotificationMaxAttempts)
	}
	page, err := app.MemberStore.QueryEvents(EventQuery{Profile: job.Profile, IncludeSystem: true, Limit: 100})
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	failed, retrying := 0, 0
	for _, event := range page.Events {
		if event.JobID != job.ID {
			continue
		}
		switch event.Action {
		case "wechat.failed":
			failed++
			if !strings.Contains(event.Message, "notification_event=open") {
				t.Fatalf("final failed event missing notification type: %+v", event)
			}
		case "wechat.retrying":
			retrying++
		}
	}
	if failed != 1 || retrying != webAWSLifecycleNotificationMaxAttempts-1 {
		t.Fatalf("failed=%d retrying=%d events=%+v", failed, retrying, page.Events)
	}
}

func TestWebAWSLifecycleWebhookConfigChangeResetsExhaustion(t *testing.T) {
	t.Setenv(envWechatWebhookURL, "")
	app, configPath := newWebAWSLifecycleTestApp(t)
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	app.JobManager.Now = func() time.Time { return now }
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err == nil {
		t.Fatal("missing webhook should exhaust notification")
	}
	exhausted, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load exhausted job: %v", err)
	}
	if exhausted.LifecycleNotifyConfigFingerprint == "" ||
		exhausted.LifecycleNotifyConfigFingerprint == os.Getenv(envWechatWebhookURL) {
		t.Fatalf("configuration fingerprint is missing or not one-way: %+v", exhausted)
	}

	t.Setenv(envWechatWebhookURL, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=new-secret")
	deliveries := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		deliveries++
		return nil
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("config-change retry: %v", err)
	}
	recovered, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load recovered job: %v", err)
	}
	if deliveries != 1 || recovered.LifecycleNotifyAttempts != 1 ||
		!recovered.LifecycleNotifyExhaustedAt.IsZero() ||
		!recovered.LifecycleNotifyFailureRecordedAt.IsZero() ||
		recovered.LifecycleNotifiedAt != now {
		t.Fatalf("config-change recovery = deliveries=%d job=%+v", deliveries, recovered)
	}
	if recovered.LifecycleNotifyConfigFingerprint == exhausted.LifecycleNotifyConfigFingerprint ||
		strings.Contains(recovered.LifecycleNotifyConfigFingerprint, "new-secret") {
		t.Fatalf("configuration fingerprint did not safely change: before=%q after=%q",
			exhausted.LifecycleNotifyConfigFingerprint, recovered.LifecycleNotifyConfigFingerprint)
	}
}

func TestWebAWSLifecycleMissingWebhookExhaustsWithoutFalseSuccessOrRepeat(t *testing.T) {
	t.Setenv(envWechatWebhookURL, "")
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err == nil {
		t.Fatal("missing webhook must fail lifecycle notification")
	}
	first, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load failed job: %v", err)
	}
	if first.LifecycleNotifyAttempts != 1 || first.LifecycleNotifyExhaustedAt.IsZero() ||
		first.LifecycleNotifyFailureRecordedAt.IsZero() || !first.LifecycleNotifiedAt.IsZero() ||
		!first.LifecycleNotifyClaimedAt.IsZero() {
		t.Fatalf("missing webhook lifecycle state = %+v", first)
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("repeat exhausted scan: %v", err)
	}
	second, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("reload failed job: %v", err)
	}
	if second.LifecycleNotifyAttempts != 1 || !second.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("missing webhook was retried or marked notified: %+v", second)
	}
	page, err := app.MemberStore.QueryEvents(EventQuery{Profile: job.Profile, IncludeSystem: true, Limit: 50})
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	counts := map[string]int{}
	for _, event := range page.Events {
		if event.JobID != job.ID {
			continue
		}
		counts[event.Action]++
		if event.Action == "wechat.failed" && event.ErrorCode != "notification_error" {
			t.Fatalf("missing webhook error code = %q", event.ErrorCode)
		}
	}
	if counts["wechat.pending"] != 1 || counts["wechat.failed"] != 1 ||
		counts["wechat.sent"] != 0 || counts["wechat.retrying"] != 0 {
		t.Fatalf("missing webhook lifecycle events = %+v", counts)
	}
	for _, entry := range readTestLogEntries(t, app.LogManager) {
		if strings.Contains(entry.Message, envWechatWebhookURL) {
			t.Fatalf("webhook environment name leaked to logs: %+v", entry)
		}
	}
}

func TestWebAWSLifecycleDoesNotRecordRetryingWhenClaimClearFails(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		path, err := app.JobManager.JobPath(job.ID)
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		return errors.New("temporary webhook failure")
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err == nil {
		t.Fatal("scan should fail when claim cannot be cleared")
	}
	page, err := app.MemberStore.QueryEvents(EventQuery{Profile: job.Profile, IncludeSystem: true, Limit: 20})
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	for _, event := range page.Events {
		if event.JobID == job.ID && (event.Action == "wechat.retrying" || event.Action == "wechat.failed") {
			t.Fatalf("claim clear failure emitted terminal/retry state: %+v", event)
		}
	}
}

func TestWebAWSLifecyclePersistedNotificationClaimPreventsRedelivery(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	seedWebAWSLifecycleOwner(t, &app)
	seedWebAWSLifecycleReminder(t, &app)
	claimTime := time.Date(2026, 7, 16, 2, 0, 0, 0, time.UTC)
	if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
		current.LifecycleState = JobLifecycleFinalized
		current.LifecycleFinalizedAt = claimTime
		current.LifecycleNotifyClaimedAt = claimTime
		return current, nil
	}); err != nil {
		t.Fatalf("persist notification claim: %v", err)
	}
	notifications := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		notifications++
		return nil
	}

	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("scan claimed notification: %v", err)
	}
	got, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load claimed job: %v", err)
	}
	if notifications != 0 || got.LifecycleNotifyClaimedAt != claimTime || !got.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("persisted claim must suppress redelivery after uncertain delivery: notifications=%d job=%+v", notifications, got)
	}
}

func TestWebAWSLifecycleStaleNotificationClaimIsReclaimed(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	now := time.Date(2026, 7, 16, 3, 0, 0, 0, time.UTC)
	app.JobManager.Now = func() time.Time { return now }
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	seedWebAWSLifecycleOwner(t, &app)
	seedWebAWSLifecycleReminder(t, &app)
	staleClaim := now.Add(-webAWSLifecycleNotificationClaimLease - time.Second)
	if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
		current.LifecycleState = JobLifecycleFinalized
		current.LifecycleFinalizedAt = staleClaim
		current.LifecycleEventRecordedAt = staleClaim
		current.LifecycleNotifyClaimedAt = staleClaim
		return current, nil
	}); err != nil {
		t.Fatalf("persist stale notification claim: %v", err)
	}
	notifications := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		notifications++
		return nil
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("reclaim stale notification: %v", err)
	}
	got, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load reclaimed job: %v", err)
	}
	if notifications != 1 || !got.LifecycleNotifyClaimedAt.IsZero() || got.LifecycleNotifiedAt != now ||
		got.LifecycleNotifyAttempts != 1 {
		t.Fatalf("stale claim was not reclaimed: notifications=%d job=%+v", notifications, got)
	}
}

func TestWebAWSLifecyclePersistedNotifiedAtPreventsDuplicateSentEvent(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error { return nil }
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	page, err := app.MemberStore.QueryEvents(EventQuery{Profile: job.Profile, IncludeSystem: true, Limit: 50})
	if err != nil {
		t.Fatalf("query events: %v", err)
	}
	sent := 0
	for _, event := range page.Events {
		if event.JobID == job.ID && event.Action == "wechat.sent" {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("wechat.sent events = %d, want 1; events=%+v", sent, page.Events)
	}
}

type queryCountingMemberRepository struct {
	MemberRepository
	queryCalls int
}

func (r *queryCountingMemberRepository) QueryEvents(query EventQuery) (EventPage, error) {
	r.queryCalls++
	return r.MemberRepository.QueryEvents(query)
}

func TestWebAWSLifecycleTerminalInsertDoesNotScanEventHistory(t *testing.T) {
	app, _ := newWebAWSLifecycleTestApp(t)
	counting := &queryCountingMemberRepository{MemberRepository: app.MemberStore}
	app.MemberStore = counting
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusFailed)
	if err := app.recordWebAWSLifecycleTerminal(job, false); err != nil {
		t.Fatalf("record terminal event: %v", err)
	}
	if counting.queryCalls != 0 {
		t.Fatalf("terminal event performed %d history queries", counting.queryCalls)
	}
}

func TestWebAWSLifecycleNotificationDoesNotScanEventHistory(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	counting := &queryCountingMemberRepository{MemberRepository: app.MemberStore}
	app.MemberStore = counting
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
	}
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error { return nil }
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err != nil {
		t.Fatalf("reconcile lifecycle: %v", err)
	}
	if counting.queryCalls != 0 {
		t.Fatalf("notification performed %d history queries", counting.queryCalls)
	}
}

func TestWebAWSLifecycleStaleJobCannotMutateAfterNewerLifecycle(t *testing.T) {
	tests := []struct {
		name          string
		olderCommand  string
		newerCommand  string
		seedLifecycle bool
	}{
		{name: "older open after newer destroy", olderCommand: "open", newerCommand: "destroy"},
		{name: "older destroy after newer open", olderCommand: "destroy", newerCommand: "open", seedLifecycle: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, configPath := newWebAWSLifecycleTestApp(t)
			if tt.seedLifecycle {
				seedWebAWSLifecycleOwner(t, &app)
				seedWebAWSLifecycleReminder(t, &app)
			}
			statusCalls := 0
			app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
				statusCalls++
				if tt.olderCommand == "open" {
					return &fakeAWSClient{status: readyWebAWSLifecycleStatus()}, nil
				}
				return &fakeAWSClient{status: AWSStatus{}}, nil
			}
			older := createWebAWSLifecycleJob(t, &app, tt.olderCommand, JobStatusSuccess)
			newerSeed := older
			newerSeed.ID = ""
			newerSeed.Type = "aws-" + tt.newerCommand
			newerSeed.RequestID = "req-lifecycle-" + tt.newerCommand
			newerSeed.Status = JobStatusRunning
			newerSeed.StartedAt = older.StartedAt.Add(time.Minute)
			if _, err := app.JobManager.create(newerSeed, false); err != nil {
				t.Fatalf("seed legacy conflicting lifecycle job: %v", err)
			}

			if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, older); err != nil {
				t.Fatalf("reconcile stale job: %v", err)
			}
			if statusCalls != 0 {
				t.Fatalf("stale job made %d AWS status calls, want 0", statusCalls)
			}
			_, ownerOK, err := app.MemberStore.ProfileOwner("xcode-vnc")
			if err != nil {
				t.Fatalf("profile owner: %v", err)
			}
			if ownerOK != tt.seedLifecycle {
				t.Fatalf("owner presence=%t, want %t", ownerOK, tt.seedLifecycle)
			}
			reminder, reminderOK, err := app.MemberStore.ReleaseReminder("xcode-vnc")
			if err != nil {
				t.Fatalf("release reminder: %v", err)
			}
			if reminderOK != tt.seedLifecycle || (reminderOK && reminder.Status != ReleaseReminderStatusActive) {
				t.Fatalf("stale job mutated reminder: %+v ok=%t", reminder, reminderOK)
			}
		})
	}
}

func TestWebAWSLifecycleProfileResolutionKeepsLocalExactCandidateOnManagedCollision(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	managed := cfg.Profiles["xcode-vnc"]
	managed.AWS.AccountEmail = "other@example.com"
	if _, err := app.MemberStore.UpsertManagedProfile(managed); err != nil {
		t.Fatalf("seed colliding managed profile: %v", err)
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	resolved, err := app.resolveWebAWSLifecycleProfile(configPath, job)
	if err != nil {
		t.Fatalf("resolve exact local candidate: %v", err)
	}
	if resolved.Name != job.Profile || normalizeEmail(resolved.AWS.AccountEmail) != normalizeEmail(job.AppleEmail) {
		t.Fatalf("resolved mismatched candidate: %+v", resolved)
	}
}

func TestWebAWSLifecycleProfileResolutionAllowsMissingButRejectsInvalidLocalConfig(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	profile := cfg.Profiles["xcode-vnc"]
	if _, err := app.MemberStore.UpsertManagedProfile(profile); err != nil {
		t.Fatalf("seed managed profile: %v", err)
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	if err := os.Remove(configPath); err != nil {
		t.Fatalf("remove local config: %v", err)
	}
	if _, err := app.resolveWebAWSLifecycleProfile(configPath, job); err != nil {
		t.Fatalf("missing local config should merge managed profile: %v", err)
	}

	if err := os.WriteFile(configPath, []byte("profiles:\n  broken: ["), 0o600); err != nil {
		t.Fatalf("write invalid local config: %v", err)
	}
	if _, err := app.resolveWebAWSLifecycleProfile(configPath, job); err == nil {
		t.Fatal("invalid local config must remain an error")
	}
}

func TestWebAWSLifecycleProductionNotifierReturnsRedactedFailure(t *testing.T) {
	const secret = "super-secret-webhook-key"
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Body:       io.NopCloser(strings.NewReader(`{"errcode":1,"errmsg":"failed"}`)),
			Header:     make(http.Header),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	t.Setenv(envWechatWebhookURL, "https://example.invalid/webhook?key="+secret)
	app, _ := newWebAWSLifecycleTestApp(t)

	err := app.notifyWebAWSLifecycle("open", ReleaseReminder{ProfileName: "xcode-vnc", AppleEmail: "user@example.com"}, "", "open")
	if err == nil {
		t.Fatal("production notifier should return send failure")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("notifier error was not consistently redacted: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestWebAWSLifecycleFinalizedNotificationRetryDoesNotReadAWSAgain(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	seedWebAWSLifecycleOwner(t, &app)
	seedWebAWSLifecycleReminder(t, &app)
	if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
		current.LifecycleState = JobLifecycleFinalized
		current.LifecycleFinalizedAt = time.Now()
		return current, nil
	}); err != nil {
		t.Fatalf("finalize job: %v", err)
	}
	statusCalls := 0
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		statusCalls++
		return nil, errors.New("status should not be called")
	}
	notifications := 0
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		notifications++
		return nil
	}

	if err := app.reconcileWebAWSLifecycles(context.Background(), configPath); err != nil {
		t.Fatalf("retry notification: %v", err)
	}
	if statusCalls != 0 || notifications != 1 {
		t.Fatalf("status calls=%d notifications=%d, want 0 and 1", statusCalls, notifications)
	}
}

func TestWebAWSLifecycleStatusErrorRemainsRetryable(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		return nil, errors.New("temporary status failure")
	}
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)

	if err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job); err == nil {
		t.Fatal("expected status error")
	}
	got, err := app.JobManager.Load(job.ID)
	if err != nil {
		t.Fatalf("load job: %v", err)
	}
	if got.LifecycleState != JobLifecycleWaiting || !strings.Contains(got.LifecycleError, "temporary status failure") {
		t.Fatalf("retryable job = %+v", got)
	}
	if !got.LifecycleFinalizedAt.IsZero() || !got.LifecycleNotifiedAt.IsZero() {
		t.Fatalf("status error finalized lifecycle: %+v", got)
	}
}

func TestWebAWSLifecycleDoesNotInferAnotherAccount(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	job := createWebAWSLifecycleJob(t, &app, "open", JobStatusSuccess)
	job.AppleEmail = "other@example.com"
	if _, err := app.JobManager.Update(job.ID, func(current Job) (Job, error) {
		current.AppleEmail = job.AppleEmail
		return current, nil
	}); err != nil {
		t.Fatalf("update job account: %v", err)
	}
	statusCalls := 0
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
		statusCalls++
		return &fakeAWSClient{}, nil
	}

	err := app.reconcileWebAWSLifecycleJob(context.Background(), configPath, job)
	if err == nil || !strings.Contains(err.Error(), "other@example.com") {
		t.Fatalf("account mismatch error = %v", err)
	}
	if statusCalls != 0 {
		t.Fatalf("AWS status calls = %d, want 0", statusCalls)
	}
	got, loadErr := app.JobManager.Load(job.ID)
	if loadErr != nil {
		t.Fatalf("load job: %v", loadErr)
	}
	if got.LifecycleState != JobLifecycleWaiting || got.LifecycleError == "" {
		t.Fatalf("mismatched account job = %+v", got)
	}
}

func newWebAWSLifecycleTestApp(t *testing.T) (App, string) {
	t.Helper()
	dir := t.TempDir()
	key := writeSSHKey(t, 0o600)
	configPath := writeConfig(t, dir, key)
	var out, errOut bytes.Buffer
	app := testApp(&out, &errOut, dir)
	if _, err := app.MemberStore.AddMember("Owner", "owner@example.com", "operator"); err != nil {
		t.Fatalf("add lifecycle owner: %v", err)
	}
	return app, configPath
}

func createWebAWSLifecycleJob(t *testing.T, app *App, command string, status JobStatus) Job {
	t.Helper()
	job, err := app.JobManager.Create(Job{
		Type:                "aws-" + command,
		Profile:             "xcode-vnc",
		AppleEmail:          "user@example.com",
		RequestID:           "req-lifecycle-" + command,
		Source:              "web",
		ActorMemberID:       "member-owner",
		ActorEmail:          "owner@example.com",
		ActorName:           "Owner",
		Status:              status,
		StartedAt:           time.Date(2026, 7, 16, 1, 0, 0, 0, time.UTC),
		LifecycleOwnerEmail: "owner@example.com",
		LifecycleState:      JobLifecyclePending,
	})
	if err != nil {
		t.Fatalf("create lifecycle job: %v", err)
	}
	return job
}

func seedWebAWSLifecycleOwner(t *testing.T, app *App) {
	t.Helper()
	if _, err := app.MemberStore.AssignMember("user@example.com", "owner@example.com", "owner"); err != nil {
		t.Fatalf("assign lifecycle owner: %v", err)
	}
	if _, err := app.MemberStore.SetProfileOwner("xcode-vnc", "owner@example.com"); err != nil {
		t.Fatalf("set lifecycle owner: %v", err)
	}
}

func seedWebAWSLifecycleReminder(t *testing.T, app *App) {
	t.Helper()
	if _, err := app.MemberStore.UpsertReleaseReminder(ReleaseReminder{
		ProfileName:   "xcode-vnc",
		AppleEmail:    "user@example.com",
		HostID:        "h-1",
		HostCreatedAt: "2026-07-16T01:00:00Z",
		ReleaseDueAt:  "2026-07-17T01:00:00Z",
		OwnerEmail:    "owner@example.com",
		OwnerName:     "Owner",
		Status:        ReleaseReminderStatusActive,
	}); err != nil {
		t.Fatalf("seed lifecycle reminder: %v", err)
	}
}

func readyWebAWSLifecycleStatus() AWSStatus {
	return AWSStatus{
		Hosts: []DedicatedHostStatus{{HostID: "h-1", State: "available", CreatedAt: "2026-07-16T01:00:00Z"}},
		Instances: []InstanceStatus{{
			InstanceID: "i-1", State: "running", SystemStatus: "ok", InstanceStatusCheck: "ok", EBSStatus: "ok",
		}},
		ElasticIP: ElasticIP{InstanceID: "i-1"},
	}
}

func TestWebAWSLifecycleLegacyDeferredDestroyFinalizesAfterAWSIsClean(t *testing.T) {
	app, configPath := newWebAWSLifecycleTestApp(t)
	job, err := app.JobManager.Create(Job{
		Type: "aws-destroy", Profile: "xcode-vnc", AppleEmail: "user@example.com",
		Status: JobStatusDeferred, FinishedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	guard := &fakeEIPGuard{state: awsEIPOccupancy{HostID: "h-old", Releasing: true}}
	client := &fakeAWSClient{
		host: DedicatedHostStatus{HostID: "h-old", State: "available", Tags: managedTestTags()},
		status: AWSStatus{CallerIdentity: CallerIdentity{Account: "123456789012"},
			ElasticIP: ElasticIP{AllocationID: "eipalloc-1"}},
	}
	app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) { return client, nil }
	app.AWSService.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
	app.AWSService.ReadAWSEIP = func(context.Context, awsEIPKey) (awsEIPOccupancy, error) { return guard.state, nil }
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error {
		t.Fatal("legacy release should not send a second notification")
		return nil
	}
	ctx := context.Background()
	if err := app.reconcileWebAWSLifecycles(ctx, configPath); err != nil {
		t.Fatal(err)
	}
	if got, err := app.JobManager.Load(job.ID); err != nil || got.LifecycleState != "" || !guard.state.Releasing {
		t.Fatalf("active host must retain the release state: job=%+v occupancy=%+v err=%v", got, guard.state, err)
	}
	client.host.State = "released"
	for range 2 {
		if err := app.reconcileWebAWSLifecycles(ctx, configPath); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := app.JobManager.Load(job.ID); err != nil || got.LifecycleState != JobLifecycleFinalized ||
		got.LifecycleFinalizedAt.IsZero() || guard.state != (awsEIPOccupancy{}) {
		t.Fatalf("released host must finalize the job and clear occupancy: job=%+v occupancy=%+v err=%v", got, guard.state, err)
	}
	for _, call := range client.calls {
		if strings.HasPrefix(call, "terminate:") || strings.HasPrefix(call, "release:") || strings.HasPrefix(call, "disassociate:") {
			t.Fatalf("status reconciliation must not change AWS resources: %s", call)
		}
	}
}

func TestWebAWSJobProgressUsesLatestMatchingPhaseWithoutLogFields(t *testing.T) {
	logFile := t.TempDir() + "/job.log"
	log := strings.Repeat("previous output\n", 800) +
		"aws_open phase=allocate_host usd_per_hour=1.23 zone=usw2-az1\n" +
		"aws_open phase=capacity_rejected zone=usw2-az1\n" +
		"aws_release phase=wait_instance_termination instance=i-example\n" +
		"aws_open phase=unrecognized\n"
	if err := os.WriteFile(logFile, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	for operation, want := range map[string]string{
		"aws-open": "capacity_rejected", "aws-destroy": "wait_instance_termination",
	} {
		if got := webAWSJobProgressPhase(Job{Type: operation, Log: logFile}); got != want {
			t.Errorf("phase for %s = %q, want %q", operation, got, want)
		}
	}
}
