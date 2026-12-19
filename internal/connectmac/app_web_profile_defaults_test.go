package connectmac

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type fakeProfileDefaultsEC2 struct {
	vpc       string
	addresses []ec2types.Address
}

func (f fakeProfileDefaultsEC2) DescribeKeyPairs(_ context.Context, in *ec2.DescribeKeyPairsInput, _ ...func(*ec2.Options)) (*ec2.DescribeKeyPairsOutput, error) {
	return &ec2.DescribeKeyPairsOutput{KeyPairs: []ec2types.KeyPairInfo{{KeyName: aws.String(in.KeyNames[0])}}}, nil
}

func (f fakeProfileDefaultsEC2) DescribeSubnets(_ context.Context, in *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	return &ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{{
		SubnetId: aws.String(in.SubnetIds[0]), VpcId: aws.String(f.vpc), State: ec2types.SubnetStateAvailable,
		AvailabilityZoneId: aws.String("usw2-az1"),
	}}}, nil
}

func (f fakeProfileDefaultsEC2) DescribeSecurityGroups(_ context.Context, in *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{
		GroupId: aws.String(in.GroupIds[0]), VpcId: aws.String("vpc-default"),
	}}}, nil
}

func (f fakeProfileDefaultsEC2) DescribeAddresses(_ context.Context, _ *ec2.DescribeAddressesInput, _ ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	return &ec2.DescribeAddressesOutput{Addresses: f.addresses}, nil
}

func TestProfileFormDefaultsRequireUniqueVerifiedMatches(t *testing.T) {
	const email = "owner@example.test"
	address := ec2types.Address{
		AllocationId: aws.String("eipalloc-1"), PublicIp: aws.String("192.0.2.1"),
		Tags: []ec2types.Tag{{Key: aws.String("Apple"), Value: aws.String(email)}},
	}
	second := address
	second.AllocationId, second.PublicIp = aws.String("eipalloc-2"), aws.String("192.0.2.2")
	reference := AWSConfig{KeyName: "key-a", SecurityGroupID: "sg-a", SubnetsByAZ: map[string]string{"usw2-az1": "subnet-a"}}
	other := AWSConfig{KeyName: "key-b", SecurityGroupID: "sg-b", SubnetID: "subnet-b"}
	for _, tc := range []struct {
		name          string
		refs          []AWSConfig
		addresses     []ec2types.Address
		vpc           string
		key, net, eip bool
	}{
		{"unique", []AWSConfig{reference, reference}, []ec2types.Address{address}, "vpc-default", true, true, true},
		{"ambiguous", []AWSConfig{reference, other}, []ec2types.Address{address, second}, "vpc-default", false, false, false},
		{"different VPC", []AWSConfig{reference}, []ec2types.Address{address}, "vpc-other", true, false, true},
		{"missing owner tag", []AWSConfig{reference}, []ec2types.Address{{AllocationId: address.AllocationId, PublicIp: address.PublicIp}}, "vpc-default", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fakeProfileDefaultsEC2{vpc: tc.vpc, addresses: tc.addresses}
			defaults, incomplete := lookupProfileFormDefaults(context.Background(), client, tc.refs, email)
			if incomplete || (defaults.KeyName != "") != tc.key || (defaults.Network != nil) != tc.net || (defaults.EIP != nil) != tc.eip {
				t.Fatalf("defaults = %+v, incomplete = %v", defaults, incomplete)
			}
			if tc.name == "ambiguous" && (len(defaults.EIPChoices) != 2 || defaults.EIPChoices[1].AllocationID != "eipalloc-2") {
				t.Fatalf("expected two distinct EIP choices: %+v", defaults.EIPChoices)
			}
			if tc.eip && (defaults.EIP.AllocationID != "eipalloc-1" || defaults.EIP.PublicIP != "192.0.2.1") {
				t.Fatalf("EIP = %+v", defaults.EIP)
			}
		})
	}
}

func TestProfileFormAutomaticMacCandidatesUseConfiguredSubnet(t *testing.T) {
	profile := validAWSProfile()
	profile.AWS.AMI = AWSAMIConfig{}
	profile.AWS.AvailabilityZoneIDs = nil
	profile.AWS.InstanceTypePriority = nil
	profile.AWS.SubnetID = "subnet-a"
	profile.AWS.SubnetsByAZ = nil
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	service := AWSService{
		Now:       func() time.Time { return now },
		NewClient: func(context.Context, MacPlan) (AWSClient, error) { return &fakeAWSClient{}, nil },
		ReadMacCatalog: func(context.Context, macCatalogSource) (macCatalogSnapshot, error) {
			return macCatalogSnapshot{
				Account: "123456789012", RefreshedAt: now.Format(time.RFC3339),
				Hosts:  []macCatalogHost{{InstanceType: "mac2.metal", ZoneIDs: []string{"usw2-az1"}, Architecture: "arm64_mac", MinVersion: "11.0", USDPerHour: .65}},
				Images: []macCatalogImage{{ID: "ami-catalog", Architecture: "arm64_mac", Version: "15.6"}},
			}, nil
		},
	}
	if errs := (App{AWSService: service}).validateAWSProfile(profile); len(errs) != 0 {
		t.Fatalf("automatic profile validation = %v", errs)
	}
	_, candidates, err := service.CreateCandidates(context.Background(), profile)
	if err != nil || len(candidates) == 0 {
		t.Fatalf("candidates = %v, err = %v", candidates, err)
	}
	first := candidates[0]
	if first.AMI != "ami-catalog" || first.AvailabilityZoneID != "usw2-az1" || first.SubnetID != "subnet-a" || first.InstanceType != "mac2.metal" {
		t.Fatalf("first candidate = %+v", first)
	}
}
