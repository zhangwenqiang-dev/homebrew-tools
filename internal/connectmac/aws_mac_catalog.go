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
	Profile string `json:"profile"`
	Region  string `json:"region"`
}

type macCatalogImage struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Architecture string `json:"architecture"`
	Version      string `json:"version"`
	CreatedAt    string `json:"created_at"`
}

type macCatalogSnapshot struct {
	Account     string            `json:"account"`
	RefreshedAt string            `json:"refreshed_at"`
	Images      []macCatalogImage `json:"images"`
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
	return macCatalogSnapshot{Account: identity.Account, RefreshedAt: now.UTC().Format(time.RFC3339), Images: images}, nil
}
