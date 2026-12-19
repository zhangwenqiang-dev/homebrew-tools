package connectmac

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

type macCatalogPlanKey struct{}
type macCatalogOwnerKey struct{}

func macCatalogOwner(ctx context.Context) string {
	owner, _ := ctx.Value(macCatalogOwnerKey{}).(string)
	return owner
}

func validMacCatalogPlanToken(token string) bool {
	_, err := hex.DecodeString(token)
	return len(token) == sha256.Size*2 && err == nil
}

func macCatalogPlanToken(ctx context.Context) string {
	token, _ := ctx.Value(macCatalogPlanKey{}).(string)
	return token
}

func (s MySQLMemberStore) readMacCatalog(ctx context.Context, source macCatalogSource) (macCatalogSnapshot, error) {
	db, err := s.open()
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	defer db.Close()
	var data []byte
	err = db.QueryRowContext(ctx, `SELECT snapshot FROM cm_mac_catalog WHERE aws_profile = ? AND region = ?`,
		source.Profile, source.Region).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(data) == 0) {
		return macCatalogSnapshot{}, fmt.Errorf("no Mac AMI catalog for %s/%s", source.Profile, source.Region)
	}
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	var snapshot macCatalogSnapshot
	err = json.Unmarshal(data, &snapshot)
	return snapshot, err
}

func latestCompatibleMacImage(host macCatalogHost, images []macCatalogImage) (macCatalogImage, bool) {
	var latest macCatalogImage
	for _, image := range images {
		if !host.supports(image) {
			continue
		}
		versionOrder := compareMacImageVersions(image.Version, latest.Version)
		if latest.Version == "" || versionOrder > 0 || (versionOrder == 0 &&
			(image.CreatedAt > latest.CreatedAt || image.CreatedAt == latest.CreatedAt && image.ID < latest.ID)) {
			latest = image
		}
	}
	return latest, latest.Version != ""
}

func rankMacCatalogCandidates(snapshot macCatalogSnapshot, candidates []AWSCreateAttempt) []AWSCreateAttempt {
	ranked := make([]AWSCreateAttempt, 0, len(candidates))
	var excluded []AWSCreateAttempt
	typeOrder := make(map[string]int)
	for i, candidate := range candidates {
		if _, exists := typeOrder[candidate.InstanceType]; !exists {
			typeOrder[candidate.InstanceType] = i
		}
	}
	for _, candidate := range candidates {
		if candidate.Status != "candidate" {
			excluded = append(excluded, candidate)
			continue
		}
		candidate.AMI = ""
		candidate.Status, candidate.Detail = "catalog-unavailable", "instance type is absent from the catalog in this availability zone"
		for _, host := range snapshot.Hosts {
			if host.InstanceType != candidate.InstanceType || !slices.Contains(host.ZoneIDs, candidate.AvailabilityZoneID) {
				continue
			}
			if host.USDPerHour <= 0 {
				candidate.Status, candidate.Detail = "no-price", "no Dedicated Host hourly price in the catalog"
				break
			}
			candidate.Status, candidate.Detail = "no-compatible-ami", "no compatible macOS AMI in the catalog"
			if image, ok := latestCompatibleMacImage(host, snapshot.Images); ok {
				candidate.AMI = image.ID
				candidate.MacOSVersion = image.Version
				candidate.USDPerHour = host.USDPerHour
			}
			break
		}
		if candidate.MacOSVersion != "" {
			candidate.Status, candidate.Detail = "candidate", "ready for AllocateHost"
			ranked = append(ranked, candidate)
		} else {
			excluded = append(excluded, candidate)
		}
	}
	slices.SortStableFunc(ranked, func(a, b AWSCreateAttempt) int {
		if left, right := IsIntelMacInstanceType(a.InstanceType), IsIntelMacInstanceType(b.InstanceType); left != right {
			if left {
				return 1
			}
			return -1
		}
		if a.USDPerHour < b.USDPerHour {
			return -1
		}
		if a.USDPerHour > b.USDPerHour {
			return 1
		}
		if version := compareMacImageVersions(b.MacOSVersion, a.MacOSVersion); version != 0 {
			return version
		}
		return typeOrder[a.InstanceType] - typeOrder[b.InstanceType]
	})
	return append(ranked, excluded...)
}

func macCatalogCandidateToken(plan MacPlan, candidate AWSCreateAttempt) string {
	fields := []string{
		plan.ProfileName, plan.AccountEmail, plan.AWSProfile, plan.Region,
		plan.ElasticIPAllocationID, plan.KeyName, plan.SecurityGroupID,
		candidate.AvailabilityZoneID, candidate.SubnetID, candidate.InstanceType,
		candidate.MacOSVersion, candidate.AMI, strconv.FormatFloat(candidate.USDPerHour, 'f', -1, 64),
	}
	digest := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return hex.EncodeToString(digest[:])
}

// The domain marker invalidates confirmations issued for the older single row.
func macCatalogCandidatesToken(plan MacPlan, candidates []AWSCreateAttempt, owner string) string {
	fields := []string{"cm-mac-catalog-list-v1", owner, plan.ResourceName,
		plan.ElasticIPOwnerTag.Key, plan.ElasticIPOwnerTag.Value}
	for _, tag := range plan.Tags {
		fields = append(fields, tag.Key, tag.Value)
	}
	for _, candidate := range candidates {
		fields = append(fields, macCatalogCandidateToken(plan, candidate))
	}
	encoded, _ := json.Marshal(fields) // A slice of strings can always be encoded.
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func (s AWSService) verifiedMacCatalog(ctx context.Context, client AWSClient, plan MacPlan) (macCatalogSnapshot, error) {
	snapshot, err := s.ReadMacCatalog(ctx, macCatalogSource{Profile: plan.AWSProfile, Region: plan.Region})
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	refreshed, err := time.Parse(time.RFC3339, snapshot.RefreshedAt)
	if err != nil || now.Sub(refreshed) > 48*time.Hour {
		return macCatalogSnapshot{}, fmt.Errorf("Mac AMI catalog for %s needs a successful refresh", plan.Region)
	}
	identity, err := client.CallerIdentity(ctx)
	if err != nil {
		return macCatalogSnapshot{}, err
	}
	if snapshot.Account == "" || identity.Account != snapshot.Account {
		return macCatalogSnapshot{}, fmt.Errorf("Mac AMI catalog belongs to a different AWS account")
	}
	return snapshot, nil
}

func (s AWSService) newMacCandidates(ctx context.Context, client AWSClient, plan MacPlan, cfg AWSConfig) ([]AWSCreateAttempt, error) {
	if s.ReadMacCatalog == nil {
		if len(plan.AvailabilityZoneIDs) == 0 || plan.SelectedAMI == "" {
			return nil, fmt.Errorf("automatic Mac selection requires the server Mac AMI catalog")
		}
		return createCandidates(ctx, client, plan, cfg, false), nil
	}
	snapshot, err := s.verifiedMacCatalog(ctx, client, plan)
	if err != nil {
		return nil, err
	}
	if snapshot.PricingError != "" {
		return nil, fmt.Errorf("Mac AMI catalog has no current Dedicated Host prices: %s", snapshot.PricingError)
	}
	if err := resolveMacAvailabilityZones(ctx, client, &plan); err != nil {
		return nil, err
	}
	candidates := createCandidates(ctx, client, plan, cfg, true)
	var eligible, excluded []AWSCreateAttempt
	real, verifyNetwork := client.(RealAWSClient)
	networkChecks := make(map[string]error)
	for _, candidate := range rankMacCatalogCandidates(snapshot, candidates) {
		if verifyNetwork && candidate.Status == "candidate" {
			err, checked := networkChecks[candidate.SubnetID]
			if !checked {
				err = real.verifyMacCandidateNetwork(ctx, plan, candidate)
				networkChecks[candidate.SubnetID] = err
			}
			if err != nil {
				candidate.Status, candidate.Detail = "network-excluded", err.Error()
				candidate.USDPerHour = 0
			}
		}
		if candidate.Status == "candidate" {
			eligible = append(eligible, candidate)
		} else {
			excluded = append(excluded, candidate)
		}
	}
	if len(eligible) == 0 {
		return nil, fmt.Errorf("no eligible Mac candidate with a compatible AMI, hourly price and valid network: %s", FormatAWSCreateCandidates(excluded))
	}
	eligible[0].CatalogToken = macCatalogCandidatesToken(plan, eligible, macCatalogOwner(ctx))
	return append(eligible, excluded...), nil
}

func resolveMacAvailabilityZones(ctx context.Context, client AWSClient, plan *MacPlan) error {
	if len(plan.AvailabilityZoneIDs) > 0 {
		return nil
	}
	if len(plan.SubnetsByAZ) > 0 {
		plan.AvailabilityZoneIDs = slices.Sorted(maps.Keys(plan.SubnetsByAZ))
		return nil
	}
	if plan.SubnetID == "" {
		return fmt.Errorf("automatic availability zones require a configured subnet")
	}
	zone, err := client.SubnetAvailabilityZoneID(ctx, plan.SubnetID)
	if err != nil {
		return err
	}
	if !validAvailabilityZoneID(zone) {
		return fmt.Errorf("subnet %s has no usable availability zone ID", plan.SubnetID)
	}
	plan.AvailabilityZoneIDs = []string{zone}
	return nil
}

func (a App) withMacCatalogSelection() App {
	if a.AWSService.ReadMacCatalog != nil {
		return a
	}
	if store, ok := a.MemberStore.(MySQLMemberStore); ok {
		a.AWSService.ReadMacCatalog = store.readMacCatalog
		return a
	}
	store, ok, err := NewMySQLMemberStoreFromEnv()
	if ok && err == nil {
		a.AWSService.ReadMacCatalog = store.readMacCatalog
	} else {
		a.AWSService.ReadMacCatalog = func(context.Context, macCatalogSource) (macCatalogSnapshot, error) {
			if err != nil {
				return macCatalogSnapshot{}, err
			}
			return macCatalogSnapshot{}, fmt.Errorf("automatic Mac selection requires the server MySQL catalog")
		}
	}
	return a
}
