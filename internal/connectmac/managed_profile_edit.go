package connectmac

import (
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
)

var (
	errManagedProfileMissing    = errors.New("原 CM Profile 不存在，请刷新列表")
	errManagedProfileNameExists = errors.New("CM Profile 名称已存在")
)

type managedProfileEditIdentity struct {
	ID            string
	legacyName    string
	allowUpsert   bool
	webNamePolicy bool
}

// The returned function releases any lock that must cover the persisted update.
type managedProfileEditCheck func(original, updated Profile, data MemberData) (func(), error)

func legacyManagedProfileID(profile ManagedProfile) string {
	return "legacy-profile-" + base64.RawURLEncoding.EncodeToString([]byte(profile.Name+"\x00"+profile.CreatedAt))
}

func (s MemberStore) SaveManagedProfile(profile Profile, identity managedProfileEditIdentity, check managedProfileEditCheck) (ManagedProfile, error) {
	unlock, err := s.lockMutation()
	if err != nil {
		return ManagedProfile{}, err
	}
	defer unlock()
	return saveManagedProfileInStore(s.unlocked(), profile, identity, check)
}

func (s MySQLMemberStore) SaveManagedProfile(profile Profile, identity managedProfileEditIdentity, check managedProfileEditCheck) (ManagedProfile, error) {
	defer s.lockMutation()()
	return saveManagedProfileInStore(s.unlocked(), profile, identity, check)
}

func preserveManagedProfileDetails(profile *Profile, original Profile) {
	profile.IdentityFile, profile.Sync, profile.VNC = original.IdentityFile, original.Sync, original.VNC
	profile.AWS.Creator, profile.AWS.ShortName = original.AWS.Creator, original.AWS.ShortName
	if profile.AWS.AMI == (AWSAMIConfig{}) && profile.AWS.Profile == original.AWS.Profile && profile.AWS.Region == original.AWS.Region {
		profile.AWS.AMI = original.AWS.AMI
	}
	if profile.AWS.AccountEmail == original.AWS.AccountEmail &&
		profile.AWS.ElasticIPAllocationID == original.AWS.ElasticIPAllocationID && original.AWS.ElasticIPOwnerTag.Key != "" {
		profile.AWS.ElasticIPOwnerTag = original.AWS.ElasticIPOwnerTag
	}
	if len(profile.Tunnels) > 0 && len(original.Tunnels) > 0 {
		port := profile.Tunnels[0].LocalPort
		profile.Tunnels = original.Tunnels
		profile.Tunnels[0].LocalPort = port
	}
}

func renameManagedProfileReferences(data *MemberData, from, to string) {
	for i := range data.ProfileAccess {
		if data.ProfileAccess[i].ProfileName == from {
			data.ProfileAccess[i].ProfileName = to
		}
	}
	for i := range data.ProfileOwners {
		if data.ProfileOwners[i].ProfileName == from {
			data.ProfileOwners[i].ProfileName = to
		}
	}
	for i := range data.Reminders {
		if data.Reminders[i].ProfileName == from {
			data.Reminders[i].ProfileName = to
		}
	}
	for i := range data.TransferRecords {
		if data.TransferRecords[i].ProfileName == from {
			data.TransferRecords[i].ProfileName = to
		}
	}
}

var managedProfileNameSeparators = regexp.MustCompile(`[^a-z0-9]+`)
var managedProfileAppleEmail = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

func generatedManagedProfileName(email, region string) string {
	email = strings.TrimSpace(email)
	if !managedProfileAppleEmail.MatchString(email) || !awsCenterRegion.MatchString(region) {
		return ""
	}
	local, _, _ := strings.Cut(email, "@")
	local = strings.Trim(managedProfileNameSeparators.ReplaceAllString(strings.ToLower(local), "-"), "-")
	if local == "" {
		return ""
	}
	switch region {
	case "us-east-1":
		region = "use1"
	case "us-east-2":
		region = "use2"
	case "us-west-1":
		region = "usw1"
	case "us-west-2":
		region = "usw2"
	}
	return local + "-" + region
}
