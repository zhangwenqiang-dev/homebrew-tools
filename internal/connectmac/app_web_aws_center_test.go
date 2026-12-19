package connectmac

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestAWSProfileRegistryPersistsAndDeduplicatesCatalogSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "members.json")
	store := NewMemberStore(path)
	profile := validAWSProfile()
	profile.AWS.Profile, profile.AWS.Region = "existing", "us-east-1"
	if _, err := store.UpsertManagedProfile(profile); err != nil {
		t.Fatal(err)
	}
	entry := macCatalogSource{Profile: "cm-user", Region: "us-west-2"}
	for _, source := range []macCatalogSource{entry, entry, {Profile: "existing", Region: "us-east-1"}} {
		if _, err := store.AddAWSProfileSource(source); err != nil {
			t.Fatal(err)
		}
	}
	reopened := NewMemberStore(path)
	if _, err := reopened.UpdateWebSettings(WebSettings{ShowReleased: true}); err != nil {
		t.Fatal(err)
	}
	data, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []macCatalogSource{entry, {Profile: "existing", Region: "us-east-1"}}
	if !slices.Equal(data.AWSProfiles, want) || !slices.Equal(awsCatalogSources(data), want) {
		t.Fatalf("configured AWS Profiles = %v, catalog sources = %v", data.AWSProfiles, awsCatalogSources(data))
	}
}
