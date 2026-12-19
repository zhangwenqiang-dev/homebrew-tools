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

type testHostCapacityError struct{}

func (testHostCapacityError) Error() string     { return "InsufficientHostCapacity" }
func (testHostCapacityError) ErrorCode() string { return "InsufficientHostCapacity" }

type fallbackAWSClient struct {
	*fakeAWSClient
	allocations []AWSCreateAttempt
	failures    []error
}

func (c *fallbackAWSClient) AllocateHost(_ context.Context, _ MacPlan, zone, instance string) (string, error) {
	c.allocations = append(c.allocations, AWSCreateAttempt{AvailabilityZoneID: zone, InstanceType: instance})
	if index := len(c.allocations) - 1; index < len(c.failures) {
		return "", c.failures[index]
	}
	return "h-created", nil
}

func TestAWSEIPConfirmedCatalogFallback(t *testing.T) {
	capacity := testHostCapacityError{}
	for _, tc := range []struct {
		name        string
		failures    []error
		launchError error
		stale       bool
		want        []string
		wantSuccess bool
	}{
		{"same machine next zone", []error{capacity}, nil, false, []string{"mac2.metal/usw2-az1", "mac2.metal/usw2-az2"}, true},
		{"ARM before x86", []error{capacity, capacity}, nil, false, []string{"mac2.metal/usw2-az1", "mac2.metal/usw2-az2", "mac1.metal/usw2-az1"}, true},
		{"unknown AWS result stops", []error{errors.New("connection lost")}, nil, false, []string{"mac2.metal/usw2-az1"}, false},
		{"launch failure stops on allocated host", nil, errors.New("RunInstances failed"), false, []string{"mac2.metal/usw2-az1"}, false},
		{"old plan stops before any mutation", nil, nil, true, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := validAWSProfile()
			profile.AWS.InstanceTypePriority = []string{"mac1.metal", "mac2.metal"}
			profile.AWS.AllowIntelFallback = true
			profile.AWS.SubnetsByAZ = map[string]string{"usw2-az1": profile.AWS.SubnetID, "usw2-az2": "subnet-2"}
			fake := &fakeAWSClient{eip: ElasticIP{Tags: []AWSTagConfig{profile.AWS.ElasticIPOwnerTag}}, subnetAZs: map[string]string{"subnet-2": "usw2-az2"}, runErr: tc.launchError}
			client := &fallbackAWSClient{fakeAWSClient: fake, failures: tc.failures}
			guard := &fakeEIPGuard{}
			service := testAWSService(fake)
			service.NewClient = func(context.Context, MacPlan) (AWSClient, error) { return client, nil }
			service.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
			service.ReadMacCatalog = func(context.Context, macCatalogSource) (macCatalogSnapshot, error) {
				return macCatalogSnapshot{Account: "123456789012", RefreshedAt: "2026-06-03T00:00:00Z",
					Hosts: []macCatalogHost{
						{InstanceType: "mac2.metal", Architecture: "arm64_mac", MinVersion: "11.0", ZoneIDs: []string{"usw2-az1", "usw2-az2"}, USDPerHour: .65},
						{InstanceType: "mac1.metal", Architecture: "x86_64_mac", MinVersion: "11.0", ZoneIDs: []string{"usw2-az1"}, USDPerHour: .5},
					}, Images: []macCatalogImage{
						{ID: "ami-27", Architecture: "arm64_mac", Version: "27.2.1"},
						{ID: "ami-15", Architecture: "x86_64_mac", Version: "15.8.3"},
					}}, nil
			}
			plan, candidates, err := service.CreateCandidates(context.Background(), profile)
			if err != nil || len(candidates) != 4 || candidates[3].Status != "catalog-unavailable" {
				t.Fatalf("preview: candidates=%v err=%v", candidates, err)
			}
			token := candidates[0].CatalogToken
			if tc.stale {
				token = macCatalogCandidateToken(plan, candidates[0])
			}
			ctx := context.WithValue(context.Background(), macCatalogPlanKey{}, token)
			_, result, err := service.Create(ctx, profile)
			var attempted []string
			for _, row := range client.allocations {
				attempted = append(attempted, row.InstanceType+"/"+row.AvailabilityZoneID)
			}
			if !slices.Equal(attempted, tc.want) || (err == nil) != tc.wantSuccess {
				t.Fatalf("attempts=%v expected=%v result=%+v err=%v", attempted, tc.want, result, err)
			}
			if tc.wantSuccess && (result.HostID != "h-created" || guard.state.HostID != result.HostID) {
				t.Fatalf("successful host not retained: result=%+v state=%+v", result, guard.state)
			}
			for _, call := range fake.calls {
				if strings.HasPrefix(call, "release:") || strings.HasPrefix(call, "terminate:") {
					t.Fatalf("unexpected AWS mutation: %s", call)
				}
			}
		})
	}
}

func TestAWSEIPPendingNewHostIsRetainedForReuse(t *testing.T) {
	ctx := context.Background()
	profile := validAWSProfile()
	guard := &fakeEIPGuard{}
	fake := &fakeAWSClient{eip: ElasticIP{Tags: []AWSTagConfig{profile.AWS.ElasticIPOwnerTag}}}
	client := &fallbackAWSClient{fakeAWSClient: fake}
	service := testAWSService(fake)
	service.NewClient = func(context.Context, MacPlan) (AWSClient, error) { return client, nil }
	service.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
	plan, err := service.Plan(profile)
	if err != nil {
		t.Fatal(err)
	}
	fake.host = DedicatedHostStatus{
		HostID: "h-created", State: "pending", InstanceType: plan.SelectedInstanceType,
		ZoneID: plan.AvailabilityZoneIDs[0], Tags: managedRequiredTags(plan),
	}
	_, _, err = service.Create(ctx, profile)
	var stopped AWSCreateAttemptsError
	if !errors.As(err, &stopped) || stopped.Stage != "check-host" || stopped.HostID != fake.host.HostID ||
		len(client.allocations) != 1 || guard.state.HostID != fake.host.HostID {
		t.Fatalf("pending host must stop and remain occupied: err=%v allocations=%v state=%+v", err, client.allocations, guard.state)
	}
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "run:") || strings.HasPrefix(call, "terminate:") || strings.HasPrefix(call, "release:") {
			t.Fatalf("pending host triggered unexpected mutation: %s", call)
		}
	}
	_, status, err := reconcileMacEIP(ctx, client, plan, guard)
	if err != nil || AWSOpenAction(status).Kind != "blocked" {
		t.Fatalf("pending host must block a new allocation: status=%+v err=%v", status, err)
	}
	fake.host.State = "available"
	_, result, err := service.LaunchOnHost(ctx, profile, fake.host.HostID)
	if err != nil || result.HostID != fake.host.HostID || result.InstanceID == "" || len(client.allocations) != 1 {
		t.Fatalf("available host must be reused: result=%+v err=%v allocations=%v", result, err, client.allocations)
	}
}

func TestAWSEIPReleaseWithoutProfileAMIOrCatalog(t *testing.T) {
	profile := validAWSProfile()
	profile.AWS.AMI = AWSAMIConfig{}
	host := DedicatedHostStatus{HostID: "h-1", State: "available", Tags: managedTestTags()}
	fake := &fakeAWSClient{host: host, status: AWSStatus{
		Hosts:     []DedicatedHostStatus{host},
		Instances: []InstanceStatus{{InstanceID: "i-1", HostID: "h-1", State: "running", Tags: managedTestTags()}},
		ElasticIP: ElasticIP{AllocationID: profile.AWS.ElasticIPAllocationID, AssociationID: "assoc-1", InstanceID: "i-1"},
	}}
	guard := &fakeEIPGuard{}
	service := testAWSService(fake)
	service.LockAWSEIP = func(context.Context, awsEIPKey) (awsEIPGuard, error) { return guard, nil }
	service.ReadMacCatalog = func(context.Context, macCatalogSource) (macCatalogSnapshot, error) {
		t.Fatal("release must not read the Mac AMI catalog")
		return macCatalogSnapshot{}, errors.New("catalog unavailable")
	}

	ctx := context.Background()
	app := App{AWSService: service}
	if errs := app.validateAWSProfile(profile); len(errs) != 0 {
		t.Fatalf("profile with no AMI failed validation: %v", errs)
	}
	plan, status, err := service.StatusWithOptions(ctx, profile, AWSStatusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	preview := FormatMacDestroyPreviewWithStatus(plan, status)
	for _, expected := range []string{"host=h-1", "instance=i-1", "elastic_ip=" + profile.AWS.ElasticIPAllocationID, "retained=true"} {
		if !strings.Contains(preview, expected) {
			t.Fatalf("preview missing %q: %s", expected, preview)
		}
	}
	_, first, err := service.Destroy(ctx, profile)
	if err != nil || !slices.Equal(first.TerminatedInstances, []string{"i-1"}) || len(first.DeferredHosts) != 1 ||
		!first.DisassociatedElasticIP || slices.Contains(fake.calls, "release:h-1") {
		t.Fatalf("first release = %+v, err = %v, calls = %v", first, err, fake.calls)
	}
	_, second, err := service.Destroy(ctx, profile)
	if err != nil || !slices.Equal(second.ReleasedHosts, []string{"h-1"}) ||
		second.RetainedElasticIP.AllocationID != profile.AWS.ElasticIPAllocationID {
		t.Fatalf("second release = %+v, err = %v", second, err)
	}
}
