package connectmac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

type fakeEIPGuard struct {
	state awsEIPOccupancy
}

func (g *fakeEIPGuard) load(context.Context) (awsEIPOccupancy, error) { return g.state, nil }
func (g *fakeEIPGuard) save(_ context.Context, state awsEIPOccupancy) error {
	g.state = state
	return nil
}
func (g *fakeEIPGuard) close() {}

type occupiedAWSClient struct {
	*fakeAWSClient
	allocate func(MacPlan) (string, error)
}

func (c occupiedAWSClient) AllocateHost(_ context.Context, plan MacPlan, _, _ string) (string, error) {
	return c.allocate(plan)
}

func TestAWSEIPUnknownAllocationBlocksNewHostUntilReconciled(t *testing.T) {
	ctx := context.Background()
	plan := validPlan(t)
	fake := &fakeAWSClient{}
	guard := &fakeEIPGuard{}
	client := occupiedAWSClient{fake, func(request MacPlan) (string, error) {
		if request.AllocationClientToken == "" || request.AllocationClientToken != guard.state.AllocationToken ||
			!hasTag(request.Tags, awsEIPTag, plan.ElasticIPAllocationID) {
			t.Fatal("allocation intent and tags must exist before AWS is called")
		}
		return "", errors.New("connection lost while allocating")
	}}
	if _, err := (AWSService{}).allocateMacHost(ctx, client, plan, AWSCreateAttempt{}, guard); err == nil {
		t.Fatal("expected allocation error")
	}
	if _, _, err := reconcileMacEIP(ctx, client, plan, guard); err == nil {
		t.Fatal("unknown AWS outcome must block a new allocation")
	}
	fake.host = DedicatedHostStatus{HostID: "h-recovered", State: "available", Tags: append(managedTestTags(),
		AWSTagConfig{Key: awsEIPTag, Value: plan.ElasticIPAllocationID},
		AWSTagConfig{Key: awsAllocationTag, Value: guard.state.AllocationToken})}
	fake.allHosts = []DedicatedHostStatus{fake.host}
	state, status, err := reconcileMacEIP(ctx, client, plan, guard)
	if err != nil || state.HostID != "h-recovered" || state.AllocationToken != "" || AWSOpenAction(status).Kind != "launch-on-host" {
		t.Fatalf("reconcile state=%+v status=%+v err=%v", state, status, err)
	}
	fake.host.State = "released"
	fake.allHosts = nil
	state, status, err = reconcileMacEIP(ctx, client, plan, guard)
	if err != nil || state != (awsEIPOccupancy{}) || AWSOpenAction(status).Kind != "create" {
		t.Fatalf("released host must clear occupancy: state=%+v status=%+v err=%v", state, status, err)
	}
}

func TestAWSEIPReleaseDefersHostAndKeepsOccupancy(t *testing.T) {
	fake := &fakeAWSClient{status: AWSStatus{
		Hosts:     []DedicatedHostStatus{{HostID: "h-1", State: "available", Tags: managedTestTags()}},
		Instances: []InstanceStatus{{InstanceID: "i-1", HostID: "h-1", State: "running", Tags: managedTestTags()}},
		ElasticIP: ElasticIP{AssociationID: "assoc-1", InstanceID: "i-1"},
	}}
	guard := &fakeEIPGuard{}
	service := testAWSService(fake)
	service.LockAWSEIP = func(_ context.Context, key awsEIPKey) (awsEIPGuard, error) {
		if key.Account != "123456789012" || key.Region == "" || key.AllocationID == "" {
			t.Fatalf("incomplete key: %+v", key)
		}
		return guard, nil
	}
	_, result, err := service.Destroy(context.Background(), validAWSProfile())
	if err != nil || len(result.DeferredHosts) != 1 || !guard.state.Releasing || guard.state.HostID != "h-1" {
		t.Fatalf("result=%+v occupancy=%+v err=%v", result, guard.state, err)
	}
	if slices.Contains(fake.calls, "release:h-1") {
		t.Fatal("host release must be deferred")
	}
}

func TestMySQLAWSEIPCrossProcess(t *testing.T) {
	dsn := os.Getenv("CM_TEST_OCCUPANCY_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set CM_TEST_OCCUPANCY_MYSQL_DSN to an isolated MySQL test database")
	}
	ctx := context.Background()
	store := MySQLMemberStore{DSN: dsn}
	key := awsEIPKey{Account: "123456789012", Region: "us-west-2", AllocationID: "eipalloc-test"}
	if os.Getenv("CM_TEST_OCCUPANCY_MYSQL_CHILD") == "1" {
		if guard, err := store.lockAWSEIP(ctx, key); err == nil {
			guard.close()
			t.Fatal("a separate process acquired the same EIP")
		} else if !strings.Contains(err.Error(), "holds the lock") {
			t.Fatal(err)
		}
		key.Region = "us-east-1"
		guard, err := store.lockAWSEIP(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		guard.close()
		return
	}
	db, err := store.open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(mysqlEIPOccupancyTable); err != nil {
		t.Fatal(err)
	}
	guard, err := store.lockAWSEIP(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if guard != nil {
			guard.close()
		}
	}()
	state := awsEIPOccupancy{HostID: "h-test", Releasing: true}
	if err := guard.save(ctx, state); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestMySQLAWSEIPCrossProcess$")
	child.Env = append(os.Environ(), "CM_TEST_OCCUPANCY_MYSQL_CHILD=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatal(fmt.Errorf("separate process: %w: %s", err, output))
	}
	guard.close()
	guard = nil
	next, err := store.lockAWSEIP(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer next.close()
	if actual, err := next.load(ctx); err != nil || actual != state {
		t.Fatalf("durable occupancy after lock release: %+v, %v", actual, err)
	}
	if err := next.save(ctx, awsEIPOccupancy{}); err != nil {
		t.Fatal(err)
	}
}
