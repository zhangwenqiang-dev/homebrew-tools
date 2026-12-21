package connectmac

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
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
		phase, err := service.advanceRelease(context.Background(), validAWSProfile(), restored)
		if phase != want || err != nil {
			t.Fatalf("want %s got %s: %v", want, phase, err)
		}
		target.Phase = phase
	}
	step("disassociate_eip")
	step("wait_instance_termination")
	fake.host.State = "pending"
	step("wait_host_release")
	step("wait_host_release")
	if slices.Contains(fake.calls, "release:h-1") {
		t.Fatal("released while pending")
	}
	fake.host.State = "available"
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
		if count != 1 {
			t.Fatal(fake.calls)
		}
	}
}
