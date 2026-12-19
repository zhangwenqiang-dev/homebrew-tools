package connectmac

import (
	"slices"
	"testing"
)

func TestMacCatalogRanksArchitectureVersionThenPrice(t *testing.T) {
	const zone = "usw2-az1"
	snapshot := macCatalogSnapshot{
		Images: []macCatalogImage{
			{ID: "ami-arm-old", Architecture: "arm64_mac", Version: "26.10"},
			{ID: "ami-arm-new", Architecture: "arm64_mac", Version: "27.2.1"},
			{ID: "ami-intel", Architecture: "x86_64_mac", Version: "15.8.3"},
		},
		Hosts: []macCatalogHost{
			{InstanceType: "mac1.metal", ZoneIDs: []string{zone}, Architecture: "x86_64_mac", MinVersion: "11.0", USDPerHour: .1},
			{InstanceType: "mac-m4.metal", ZoneIDs: []string{zone}, Architecture: "arm64_mac", MinVersion: "15.6", USDPerHour: 1.2},
			{InstanceType: "mac2.metal", ZoneIDs: []string{zone}, Architecture: "arm64_mac", MinVersion: "11.0", USDPerHour: .65},
			{InstanceType: "mac-m4max.metal", ZoneIDs: []string{zone}, Architecture: "arm64_mac", USDPerHour: .3},
			{InstanceType: "mac2-m2.metal", ZoneIDs: []string{"usw2-az2"}, Architecture: "arm64_mac", MinVersion: "13.2", USDPerHour: .3},
		},
	}
	var input []AWSCreateAttempt
	for _, h := range snapshot.Hosts {
		input = append(input, AWSCreateAttempt{InstanceType: h.InstanceType, AvailabilityZoneID: zone, Status: "candidate"})
	}
	ranked := rankMacCatalogCandidates(snapshot, input)
	var actual []string
	for _, c := range ranked {
		actual = append(actual, c.InstanceType+" "+c.AMI)
	}
	want := []string{"mac2.metal ami-arm-new", "mac-m4.metal ami-arm-new", "mac1.metal ami-intel", "mac-m4max.metal ", "mac2-m2.metal "}
	if !slices.Equal(actual, want) {
		t.Fatalf("ranked = %v, want %v", actual, want)
	}
	if ranked[3].Status != "no-compatible-ami" || ranked[4].Status != "catalog-unavailable" {
		t.Fatalf("missing exclusion reasons: %+v", ranked[3:])
	}
	token := macCatalogCandidateToken(MacPlan{Region: "us-west-2"}, ranked[0])
	ranked[0].USDPerHour = .7
	if token == macCatalogCandidateToken(MacPlan{Region: "us-west-2"}, ranked[0]) {
		t.Fatal("changed hourly price must invalidate confirmation")
	}
}

func TestMacCatalogConfirmationCoversLaterCandidatesAndOrder(t *testing.T) {
	plan := MacPlan{Region: "us-west-2"}
	candidates := []AWSCreateAttempt{
		{InstanceType: "mac2.metal", AvailabilityZoneID: "usw2-az1", USDPerHour: .65},
		{InstanceType: "mac2.metal", AvailabilityZoneID: "usw2-az2", USDPerHour: .65},
	}
	token := macCatalogCandidatesToken(plan, candidates, "owner@example.com")
	changed := slices.Clone(candidates)
	changed[1].AMI = "ami-changed"
	reversed := []AWSCreateAttempt{candidates[1], candidates[0]}
	if token == macCatalogCandidatesToken(plan, changed, "owner@example.com") ||
		token == macCatalogCandidatesToken(plan, reversed, "owner@example.com") ||
		token == macCatalogCandidatesToken(plan, candidates, "other@example.com") ||
		token == macCatalogCandidateToken(plan, candidates[0]) {
		t.Fatal("confirmation must bind the entire ordered list")
	}
}
