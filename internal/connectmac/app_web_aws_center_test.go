package connectmac

import (
	"errors"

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

func TestAWSProfileRegistryEditAndDelete(t *testing.T) {
	store := NewMemberStore(filepath.Join(t.TempDir(), "members.json"))
	original := macCatalogSource{Profile: "old", Region: "us-west-2"}
	replacement := macCatalogSource{Profile: "new", Region: "us-east-1"}
	if _, err := store.AddAWSProfileSource(original); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddAWSProfileSource(replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChangeAWSProfileSource(original, &replacement); !errors.Is(err, errAWSProfileSourceExists) {
		t.Fatalf("duplicate replacement: %v", err)
	}
	if _, err := store.ChangeAWSProfileSource(replacement, nil); err != nil {
		t.Fatal(err)
	}
	sources, err := store.ChangeAWSProfileSource(original, &replacement)
	if err != nil || !slices.Equal(sources, []macCatalogSource{replacement}) {
		t.Fatalf("edited sources = %v, err = %v", sources, err)
	}
	profile := validAWSProfile()
	profile.AWS.Profile, profile.AWS.Region = replacement.Profile, replacement.Region
	if _, err := store.UpsertManagedProfile(profile); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetManagedProfileEnabled(profile.Name, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChangeAWSProfileSource(replacement, nil); !errors.Is(err, errAWSProfileSourceInUse) {
		t.Fatalf("deleting a referenced source: %v", err)
	}
	if _, err := store.ChangeAWSProfileSource(replacement, &original); !errors.Is(err, errAWSProfileSourceInUse) {
		t.Fatalf("editing a referenced source: %v", err)
	}
}
