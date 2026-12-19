package connectmac

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type macCatalogSource struct {
	ID      string `json:"id,omitempty"`
	Profile string `json:"profile"`
	Region  string `json:"region"`
}

type macCatalogImage struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Architecture string `json:"architecture"`
	Version      string `json:"version"`
	CreatedAt    string `json:"created_at"`
	MaxXcode     string `json:"max_xcode,omitempty"`
}

type macCatalogHost struct {
	InstanceType string   `json:"instance_type"`
	ZoneIDs      []string `json:"zone_ids"`
	Architecture string   `json:"architecture"`
	MinVersion   string   `json:"min_version,omitempty"`
	USDPerHour   float64  `json:"usd_per_hour,omitempty"`
}

type macCatalogSnapshot struct {
	Hosts        []macCatalogHost  `json:"hosts"`
	PricingError string            `json:"pricing_error,omitempty"`
	Account      string            `json:"account"`
	RefreshedAt  string            `json:"refreshed_at"`
	Images       []macCatalogImage `json:"images"`
}

var macImageVersion = regexp.MustCompile(`^amzn-ec2-macos-([0-9]+(?:\.[0-9]+){1,2})-`)

func compareMacImageVersions(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for index := 0; index < 3; index++ {
		var x, y int
		if index < len(left) {
			x, _ = strconv.Atoi(left[index])
		}
		if index < len(right) {
			y, _ = strconv.Atoi(right[index])
		}
		if x != y {
			return x - y
		}
	}
	return 0
}

// Highest stable versions listed by Apple as of 2026-12-18.
// https://developer.apple.com/xcode/system-requirements/
func maxXcodeForMacOS(version string) string {
	for _, requirement := range [...]struct{ min, before, xcode string }{
		{"26.6", "28.0", "27.3"},
		{"26.2", "26.6", "26.6"},
		{"26.0", "26.2", "26.3"},
		{"15.6", "16.0", "26.3"},
		{"15.3", "15.6", "16.4"},
		{"15.2", "15.3", "16.3"},
		{"15.0", "15.2", "16.2"},
		{"14.5", "15.0", "16.2"},
		{"14.0", "14.5", "15.4"},
		{"13.5", "14.0", "15.2"},
		{"13.0", "13.5", "14.3.1"},
		{"12.5", "13.0", "14.2"},
	} {
		if compareMacImageVersions(version, requirement.min) >= 0 &&
			compareMacImageVersions(version, requirement.before) < 0 {
			return requirement.xcode
		}
	}
	return ""
}

func macCatalogImageFromEC2(image ec2types.Image, now time.Time) (macCatalogImage, bool) {
	name := aws.ToString(image.Name)
	version := macImageVersion.FindStringSubmatch(name)
	architecture := string(image.Architecture)
	if len(version) == 0 || (architecture != "arm64_mac" && architecture != "x86_64_mac") ||
		image.State != ec2types.ImageStateAvailable || aws.ToString(image.ImageId) == "" {
		return macCatalogImage{}, false
	}
	if image.DeprecationTime != nil {
		deprecation, err := time.Parse(time.RFC3339, *image.DeprecationTime)
		if err != nil || !deprecation.After(now) {
			return macCatalogImage{}, false
		}
	}
	return macCatalogImage{
		ID: aws.ToString(image.ImageId), Name: name, Architecture: architecture,
		Version: version[1], CreatedAt: aws.ToString(image.CreationDate),
	}, true
}

func fetchMacCatalog(ctx context.Context, source macCatalogSource, now time.Time) (macCatalogSnapshot, error) {
	client, err := NewRealAWSClient(ctx, MacPlan{AWSProfile: source.Profile, Region: source.Region})
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	identity, err := client.CallerIdentity(ctx)
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	pages := ec2.NewDescribeImagesPaginator(client.ec2, &ec2.DescribeImagesInput{
		Owners: []string{"amazon"},
		Filters: []ec2types.Filter{
			{Name: aws.String("name"), Values: []string{"amzn-ec2-macos-*"}},
			{Name: aws.String("architecture"), Values: []string{"arm64_mac", "x86_64_mac"}},
			{Name: aws.String("state"), Values: []string{"available"}},
		},
	})
	images := make([]macCatalogImage, 0)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return macCatalogSnapshot{}, fmt.Errorf("describe official Mac AMIs: %w", err)
		}
		for _, image := range page.Images {
			if parsed, ok := macCatalogImageFromEC2(image, now); ok {
				images = append(images, parsed)
			}
		}
	}
	if len(images) == 0 {
		return macCatalogSnapshot{}, fmt.Errorf("no available official Mac AMIs found in %s", source.Region)
	}
	slices.SortFunc(images, func(a, b macCatalogImage) int {
		if version := compareMacImageVersions(b.Version, a.Version); version != 0 {
			return version
		}
		if created := strings.Compare(b.CreatedAt, a.CreatedAt); created != 0 {
			return created
		}
		return strings.Compare(a.ID, b.ID)
	})
	hosts, err := client.macCatalogHostOfferings(ctx)
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	prices, priceErr := fetchMacHostPrices(ctx, client.config, source.Region)
	snapshot := macCatalogSnapshot{Account: identity.Account, RefreshedAt: now.UTC().Format(time.RFC3339), Images: images, Hosts: hosts}
	if priceErr != nil {
		snapshot.PricingError = priceErr.Error()
	}
	for i := range snapshot.Hosts {
		snapshot.Hosts[i].USDPerHour = prices[snapshot.Hosts[i].InstanceType]
	}
	return snapshot, nil
}

// These lower bounds come from AWS EC2 Mac instance details and AMI release
// notes. A newly offered family without a documented minimum is display-only.
var macMinimumVersionByType = map[string]string{
	"mac1.metal": "11.0", "mac2.metal": "11.0", "mac2-m1ultra.metal": "13.0",
	"mac2-m2.metal": "13.2", "mac2-m2pro.metal": "13.2",
	"mac-m4.metal": "15.6", "mac-m4pro.metal": "15.6",
}

func (h macCatalogHost) supports(image macCatalogImage) bool {
	return h.MinVersion != "" && image.Architecture == h.Architecture &&
		compareMacImageVersions(image.Version, h.MinVersion) >= 0 &&
		(h.Architecture != "x86_64_mac" || compareMacImageVersions(image.Version, "26.0") < 0)
}

func (c RealAWSClient) macCatalogHostOfferings(ctx context.Context) ([]macCatalogHost, error) {
	var types []string
	for instanceType := range SupportedMacInstanceTypes {
		types = append(types, instanceType)
	}
	pages := ec2.NewDescribeInstanceTypeOfferingsPaginator(c.ec2, &ec2.DescribeInstanceTypeOfferingsInput{
		LocationType: ec2types.LocationTypeAvailabilityZoneId,
		Filters:      []ec2types.Filter{{Name: aws.String("instance-type"), Values: types}},
	})
	zones := make(map[string][]string)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe Mac host offerings: %w", err)
		}
		for _, entry := range page.InstanceTypeOfferings {
			instanceType, zone := string(entry.InstanceType), aws.ToString(entry.Location)
			if SupportedMacInstanceTypes[instanceType] && zone != "" {
				zones[instanceType] = append(zones[instanceType], zone)
			}
		}
	}
	slices.Sort(types)
	hosts := make([]macCatalogHost, 0, len(zones))
	for _, instanceType := range types {
		if len(zones[instanceType]) == 0 {
			continue
		}
		architecture := "arm64_mac"
		if IsIntelMacInstanceType(instanceType) {
			architecture = "x86_64_mac"
		}
		slices.Sort(zones[instanceType])
		hosts = append(hosts, macCatalogHost{
			InstanceType: instanceType, ZoneIDs: slices.Compact(zones[instanceType]),
			Architecture: architecture, MinVersion: macMinimumVersionByType[instanceType],
		})
	}
	return hosts, nil
}

func (c RealAWSClient) verifyMacCatalogAMI(ctx context.Context, candidate AWSCreateAttempt) error {
	result, err := c.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners: []string{"amazon"}, ImageIds: []string{candidate.AMI},
	})
	if err != nil {
		return fmt.Errorf("verify preview AMI %s: %w", candidate.AMI, err)
	}
	if len(result.Images) == 1 {
		image, ok := macCatalogImageFromEC2(result.Images[0], time.Now())
		architecture := "arm64_mac"
		if IsIntelMacInstanceType(candidate.InstanceType) {
			architecture = "x86_64_mac"
		}
		host := macCatalogHost{Architecture: architecture, MinVersion: macMinimumVersionByType[candidate.InstanceType]}
		if ok && image.Version == candidate.MacOSVersion && host.supports(image) {
			return nil
		}
	}
	return fmt.Errorf("preview AMI %s is no longer available or compatible; generate a new preview", candidate.AMI)
}

// readyMacOSVersion resolves the AMI of the instance actually bound to the
// profile EIP. The profile or catalog's preferred image can change after launch.
func (s AWSService) readyMacOSVersion(ctx context.Context, plan MacPlan, status AWSStatus) string {
	for _, instance := range status.Instances {
		if instance.ImageID == "" || !InstanceReady(instance, status.ElasticIP) {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		client, err := s.client(lookupCtx, plan)
		if err != nil {
			return ""
		}
		lookup, ok := client.(interface {
			macOSVersionForAMI(context.Context, string) string
		})
		if !ok {
			return ""
		}
		return lookup.macOSVersionForAMI(lookupCtx, instance.ImageID)
	}
	return ""
}

func (c RealAWSClient) macOSVersionForAMI(ctx context.Context, imageID string) string {
	result, err := c.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners: []string{"amazon"}, ImageIds: []string{imageID}, IncludeDeprecated: aws.Bool(true),
	})
	if err != nil || len(result.Images) != 1 || aws.ToString(result.Images[0].ImageId) != imageID {
		return ""
	}
	version := macImageVersion.FindStringSubmatch(aws.ToString(result.Images[0].Name))
	if len(version) == 2 {
		return version[1]
	}
	return ""
}

func (c RealAWSClient) verifyMacLaunchCandidate(ctx context.Context, plan MacPlan, candidate AWSCreateAttempt) error {
	if err := c.verifyMacCatalogAMI(ctx, candidate); err != nil {
		return err
	}
	return c.verifyMacCandidateNetwork(ctx, plan, candidate)
}

func (c RealAWSClient) verifyMacCandidateNetwork(ctx context.Context, plan MacPlan, candidate AWSCreateAttempt) error {
	subnets, err := c.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{candidate.SubnetID}})
	if err != nil {
		return fmt.Errorf("verify candidate subnet: %w", err)
	}
	if len(subnets.Subnets) != 1 || aws.ToString(subnets.Subnets[0].AvailabilityZoneId) != candidate.AvailabilityZoneID ||
		subnets.Subnets[0].State != ec2types.SubnetStateAvailable {
		return fmt.Errorf("subnet %s is not available in %s", candidate.SubnetID, candidate.AvailabilityZoneID)
	}
	vpc := aws.ToString(subnets.Subnets[0].VpcId)
	groups, err := c.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{plan.SecurityGroupID}})
	if err != nil {
		return fmt.Errorf("verify candidate security group: %w", err)
	}
	if vpc == "" || len(groups.SecurityGroups) != 1 || aws.ToString(groups.SecurityGroups[0].VpcId) != vpc {
		return fmt.Errorf("subnet %s and security group %s must belong to the same VPC", candidate.SubnetID, plan.SecurityGroupID)
	}

	pages := ec2.NewDescribeRouteTablesPaginator(c.ec2, &ec2.DescribeRouteTablesInput{
		Filters: []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{vpc}}},
	})
	var mainPublic bool
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("verify candidate subnet routing: %w", err)
		}
		for _, table := range page.RouteTables {
			public := slices.ContainsFunc(table.Routes, func(route ec2types.Route) bool {
				return aws.ToString(route.DestinationCidrBlock) == "0.0.0.0/0" &&
					route.State == ec2types.RouteStateActive && strings.HasPrefix(aws.ToString(route.GatewayId), "igw-")
			})
			for _, association := range table.Associations {
				if aws.ToString(association.SubnetId) == candidate.SubnetID {
					if public {
						return nil
					}
					return fmt.Errorf("subnet %s has no active IPv4 internet gateway route", candidate.SubnetID)
				}
				if aws.ToBool(association.Main) {
					mainPublic = public
				}
			}
		}
	}
	if !mainPublic {
		return fmt.Errorf("subnet %s has no active IPv4 internet gateway route", candidate.SubnetID)
	}
	return nil
}
