package connectmac

import (
	"context"
	"maps"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type profileNetworkDefault struct {
	Group   string            `json:"security_group_id"`
	Subnet  string            `json:"subnet_id,omitempty"`
	Subnets map[string]string `json:"subnets_by_az,omitempty"`
}

type profileEIPDefault struct {
	AllocationID string `json:"allocation_id"`
	PublicIP     string `json:"public_ip"`
}

type profileFormDefaults struct {
	KeyName    string                 `json:"key_name,omitempty"`
	Network    *profileNetworkDefault `json:"network,omitempty"`
	EIP        *profileEIPDefault     `json:"eip,omitempty"`
	EIPChoices []profileEIPDefault    `json:"eip_choices,omitempty"`
}

type profileDefaultsEC2 interface {
	DescribeKeyPairs(context.Context, *ec2.DescribeKeyPairsInput, ...func(*ec2.Options)) (*ec2.DescribeKeyPairsOutput, error)
	DescribeSubnets(context.Context, *ec2.DescribeSubnetsInput, ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeSecurityGroups(context.Context, *ec2.DescribeSecurityGroupsInput, ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error)
	DescribeAddresses(context.Context, *ec2.DescribeAddressesInput, ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error)
}

func (a App) webProfileFormDefaultsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if r.Method != http.MethodGet {
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		query := r.URL.Query()
		profile, region, email := strings.TrimSpace(query.Get("aws_profile")), strings.TrimSpace(query.Get("region")), strings.TrimSpace(query.Get("apple_email"))
		if region == "" {
			writeWebError(w, http.StatusBadRequest, "region is required")
			return
		}
		if email != "" {
			address, err := mail.ParseAddress(email)
			if err != nil || address.Address != email {
				writeWebError(w, http.StatusBadRequest, "invalid Apple email")
				return
			}
		}
		records, err := a.MemberStore.ListManagedProfiles("")
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, "could not read managed profiles")
			return
		}
		var references []AWSConfig
		for _, record := range records {
			if !record.Enabled {
				continue
			}
			saved, err := ParseSingleProfileYAML(record.ProfileYAML)
			if err == nil && saved.AWS.Profile == profile && saved.AWS.Region == region {
				references = append(references, saved.AWS)
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		client, err := NewRealAWSClient(ctx, MacPlan{AWSProfile: profile, Region: region})
		if err != nil {
			writeWebError(w, http.StatusBadGateway, "could not load the selected AWS Profile")
			return
		}
		result, incomplete := lookupProfileFormDefaults(ctx, client.ec2, references, email)
		writeWebJSON(w, webAPIResponse{OK: true, Data: map[string]interface{}{
			"defaults": result, "incomplete": incomplete,
		}})
	}
}

func lookupProfileFormDefaults(ctx context.Context, client profileDefaultsEC2, references []AWSConfig, email string) (profileFormDefaults, bool) {
	var result profileFormDefaults
	var incomplete bool
	keys := make(map[string]struct{})
	var networks []profileNetworkDefault
	for _, cfg := range references {
		if cfg.KeyName != "" {
			keys[cfg.KeyName] = struct{}{}
		}
		candidate := profileNetworkDefault{Group: cfg.SecurityGroupID, Subnet: cfg.SubnetID, Subnets: cfg.SubnetsByAZ}
		if candidate.Group == "" || (candidate.Subnet == "" && len(candidate.Subnets) == 0) {
			continue
		}
		if !slices.ContainsFunc(networks, func(other profileNetworkDefault) bool {
			return other.Group == candidate.Group && other.Subnet == candidate.Subnet && maps.Equal(other.Subnets, candidate.Subnets)
		}) {
			networks = append(networks, candidate)
		}
	}
	if len(keys) == 1 {
		for key := range keys {
			found, err := client.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{KeyNames: []string{key}})
			incomplete = incomplete || err != nil
			if err == nil && len(found.KeyPairs) == 1 && aws.ToString(found.KeyPairs[0].KeyName) == key {
				result.KeyName = key
			}
		}
	}
	if len(networks) == 1 {
		network := networks[0]
		ok, err := verifyProfileNetworkDefault(ctx, client, network)
		incomplete = incomplete || err != nil
		if ok {
			result.Network = &network
		}
	}
	if email != "" {
		addresses, err := client.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{Filters: []ec2types.Filter{
			{Name: aws.String("tag:Apple"), Values: []string{email}},
		}})
		incomplete = incomplete || err != nil
		if err == nil {
			seen := make(map[string]bool)
			for _, address := range addresses.Addresses {
				id, ip := aws.ToString(address.AllocationId), aws.ToString(address.PublicIp)
				if id == "" || ip == "" || seen[id] || !hasTag(fromEC2Tags(address.Tags), "Apple", email) {
					continue
				}
				seen[id] = true
				result.EIPChoices = append(result.EIPChoices, profileEIPDefault{AllocationID: id, PublicIP: ip})
			}
			if len(result.EIPChoices) == 1 {
				result.EIP = &result.EIPChoices[0]
			}
		}
	}
	return result, incomplete
}

func verifyProfileNetworkDefault(ctx context.Context, client profileDefaultsEC2, network profileNetworkDefault) (bool, error) {
	group, err := client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{network.Group}})
	if err != nil {
		return false, err
	}
	if len(group.SecurityGroups) != 1 || aws.ToString(group.SecurityGroups[0].GroupId) != network.Group {
		return false, nil
	}
	vpc := aws.ToString(group.SecurityGroups[0].VpcId)
	if vpc == "" {
		return false, nil
	}
	ids := make(map[string]struct{})
	if network.Subnet != "" {
		ids[network.Subnet] = struct{}{}
	}
	for _, subnet := range network.Subnets {
		ids[subnet] = struct{}{}
	}
	subnets, err := client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: slices.Sorted(maps.Keys(ids))})
	if err != nil {
		return false, err
	}
	zones := make(map[string]string)
	for _, subnet := range subnets.Subnets {
		id := aws.ToString(subnet.SubnetId)
		if _, exists := ids[id]; exists && aws.ToString(subnet.VpcId) == vpc && subnet.State == ec2types.SubnetStateAvailable {
			zones[id] = aws.ToString(subnet.AvailabilityZoneId)
		}
	}
	if len(zones) != len(ids) {
		return false, nil
	}
	for zone, subnet := range network.Subnets {
		if zones[subnet] != zone {
			return false, nil
		}
	}
	return true, nil
}
