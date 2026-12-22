package connectmac

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWebReleaseResumes(t *testing.T) {
	plan := validPlan(t)
	fake := &fakeAWSClient{host: DedicatedHostStatus{HostID: "h-1", State: "available", Tags: managedTestTags()}}
	fake.status = AWSStatus{CallerIdentity: CallerIdentity{Account: "123456789012"}, Hosts: []DedicatedHostStatus{fake.host}, Instances: []InstanceStatus{{InstanceID: "i-1", HostID: "h-1", State: "running", Tags: managedTestTags()}}, ElasticIP: ElasticIP{AllocationID: plan.ElasticIPAllocationID, AssociationID: "assoc", InstanceID: "i-1"}}
	guard := &fakeEIPGuard{}
	target, err := captureReleaseTarget(plan, fake.status)
	if err != nil {
		t.Fatal(err)
	}
	step := func(want string) {
		t.Helper()
		service := testAWSService(fake)
		service.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
		data, _ := json.Marshal(target)
		var restored webReleaseTarget
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		phase, err := service.advanceRelease(context.Background(), validAWSProfile(), &restored, func() error { return nil })
		if phase != want || err != nil {
			t.Fatalf("want %s got %s: %v", want, phase, err)
		}
		*target = restored
		target.Phase = phase
	}
	step("disassociate_eip")
	step("wait_instance_termination")
	fake.host.State = "pending"
	fake.releaseErr = releaseHostError{Code: "Client.InvalidHost.Occupied"}
	step("wait_host_release")
	step("wait_host_release")
	step("wait_host_release")
	if !slices.Contains(fake.calls, "release:h-1") {
		t.Fatal("missing first pending attempt")
	}
	fake.host.State = "available"
	fake.releaseErr = releaseHostError{Code: "Client.InvalidHost.Occupied"}
	step("wait_host_release")
	fake.releaseErr = nil
	step("verify_release")
	step("verify_release")
	fake.host.State = "released"
	step("complete")
	if fake.status.ElasticIP.AllocationID != plan.ElasticIPAllocationID || guard.state != (awsEIPOccupancy{}) {
		t.Fatal("unexpected EIP state")
	}
	for _, call := range []string{"terminate:i-1", "release:h-1", "disassociate:assoc"} {
		count := 0
		for _, got := range fake.calls {
			if got == call {
				count++
			}
		}
		want := 1
		if call == "release:h-1" {
			want = 3
		}
		if count != want {
			t.Fatal(fake.calls)
		}
	}
}

func TestWebReleaseJobSurvivesReload(t *testing.T) {
	app, path := newWebAWSLifecycleTestApp(t)
	ctx := context.Background()
	seed := Job{Type: "aws-destroy", Profile: "xcode-vnc", AppleEmail: "user@example.com", Source: "web", LifecycleState: JobLifecyclePending}
	profile, err := app.resolveWebAWSLifecycleProfile(path, seed)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := app.AWSService.Plan(profile)
	if err != nil {
		t.Fatal(err)
	}
	host := DedicatedHostStatus{HostID: "h-1", State: "pending", Tags: managedTestTags()}
	fake := &fakeAWSClient{host: host, status: AWSStatus{CallerIdentity: CallerIdentity{Account: "123456789012"}, Hosts: []DedicatedHostStatus{host}, ElasticIP: ElasticIP{AllocationID: plan.ElasticIPAllocationID}}}
	app.AWSService = testAWSService(fake)
	guard := &fakeEIPGuard{}
	app.AWSService.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
	app.WebAWSLifecycleNotifier = func(string, ReleaseReminder, string, string) error { return nil }
	job, err := app.queueWebRelease(ctx, profile, seed)
	if err != nil {
		t.Fatal(err)
	}
	clock := app.JobManager.Now()
	app.JobManager.Now = func() time.Time { return clock }
	scan := func() {
		clock = clock.Add(time.Minute)
		t.Helper()
		if err := app.reconcileWebAWSLifecycles(ctx, path); err != nil {
			t.Fatal(err)
		}
	}
	fake.releaseErr = releaseHostError{Code: "Client.InvalidHost.Occupied"}
	scan()
	scan()
	duplicate, err := app.queueWebRelease(ctx, profile, seed)
	if err != nil || duplicate.ID != job.ID || duplicate.ReleaseTarget.Phase != "wait_host_release" {
		t.Fatalf("duplicate=%+v err=%v", duplicate, err)
	}
	fake.host.State = "available"
	fake.releaseErr = nil
	scan()
	fake.host.State = "released"
	scan()
	data, err := os.ReadFile(job.Log)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if strings.Count(log, "event=request ") != 2 || strings.Count(log, "event=response ") != 2 ||
		!strings.Contains(log, "state_before=pending aws_request_id=mock-request-id result=deferred error_code=Client.InvalidHost.Occupied") ||
		!strings.Contains(log, "state_before=available aws_request_id=mock-request-id result=success") {
		t.Fatal(log)
	}
	done, err := app.JobManager.Load(job.ID)
	if err != nil || done.Status != JobStatusSuccess || done.LifecycleState != JobLifecycleFinalized || done.FinishedAt.IsZero() {
		t.Fatalf("job=%+v err=%v", done, err)
	}
}

func TestHostReleaseGate(t *testing.T) {
	now := time.Now()
	for _, state := range []string{"available", "pending", "configuring", "under-assessment", "permanent-failure", "released", "released-permanent-failure", "unknown"} {
		for _, attempted := range []bool{false, true} {
			h := DedicatedHostStatus{State: state, CreatedAt: now.Add(-25 * time.Hour).Format(time.RFC3339)}
			want := state == "available" || state == "pending" && !attempted
			if canRequestHostRelease(h, attempted, now) != want {
				t.Fatalf("state=%s attempted=%v", state, attempted)
			}
			h.CreatedAt = now.Add(-23 * time.Hour).Format(time.RFC3339)
			if canRequestHostRelease(h, attempted, now) {
				t.Fatal("early release")
			}
		}
	}
}

func TestManagedAutomaticReleaseWaitsAcrossRestart(t *testing.T) {
	app, path := newWebAWSLifecycleTestApp(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	app.JobManager.Now = func() time.Time { return now }
	r := ReleaseReminder{ProfileName: "xcode-vnc", AppleEmail: "user@example.com", HostID: "h-1", OwnerEmail: "owner@example.com", Status: ReleaseReminderStatusDueNotified, ReleaseDueAt: now.Add(-time.Hour).Format(time.RFC3339), AutoReleaseEnabled: true, AutoReleaseAt: now.Add(-time.Minute).Format(time.RFC3339), AutoReleaseState: ReleaseReminderAutoReleaseStateScheduled}
	if _, err := app.MemberStore.UpsertReleaseReminder(r); err != nil {
		t.Fatal(err)
	}
	profile, err := app.resolveAutoReleaseProfile(ctx, path, r)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := app.AWSService.Plan(profile)
	if err != nil {
		t.Fatal(err)
	}
	host := DedicatedHostStatus{HostID: r.HostID, State: "pending", Tags: managedTestTags()}
	fake := &fakeAWSClient{host: host, status: AWSStatus{CallerIdentity: CallerIdentity{Account: "123456789012"}, Hosts: []DedicatedHostStatus{host}, ElasticIP: ElasticIP{AllocationID: plan.ElasticIPAllocationID}}, releaseErr: releaseHostError{Code: "Client.InvalidHost.Occupied"}}
	app.AWSService = testAWSService(fake)
	guard := &fakeEIPGuard{}
	app.AWSService.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
	warnings := 0
	app.WebAWSLifecycleNotifier = func(event string, r ReleaseReminder, operator, description string) error {
		if event != "auto-release-stalled" || !strings.Contains(description, "90 分钟") {
			t.Fatal(event, description)
		}
		warnings++
		return nil
	}
	var events []AutoReleaseNotificationKind
	tick := func() {
		t.Helper()
		c := app.newAutoReleaseCoordinator(path)
		c.Now = func() time.Time { return now }
		c.Notify = func(n AutoReleaseNotification) error { events = append(events, n.Kind); return nil }
		if err := c.Scan(ctx); err != nil {
			t.Fatal(err)
		}
		if err := app.reconcileWebAWSLifecycles(ctx, path); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	now = now.Add(89 * time.Minute)
	tick()
	if warnings != 0 {
		t.Fatal("early warning")
	}
	now = now.Add(time.Minute)
	tick()
	now = now.Add(30 * time.Minute)
	tick()
	if warnings != 1 {
		t.Fatalf("warnings=%d", warnings)
	}
	current, _, _ := app.MemberStore.ReleaseReminder(r.ProfileName)
	if current.AutoReleaseAttempts != 1 || current.AutoReleaseLastError != "" || len(events) > 0 || strings.Count(strings.Join(fake.calls, ","), "release:h-1") != 1 {
		t.Fatalf("waiting %+v %v %v", current, events, fake.calls)
	}
	fake.host.State = "available"
	fake.releaseErr = nil
	now = now.Add(3 * time.Minute)
	tick()
	fake.host.State = "released"
	now = now.Add(3 * time.Minute)
	tick()
	tick()
	if len(events) != 1 || events[0] != AutoReleaseNotificationSuccess {
		t.Fatalf("events=%v calls=%v", events, fake.calls)
	}
}
