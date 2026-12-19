package connectmac

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestManagedProfileEditUsesStableIDAndPreservesGrants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "members.json")
	store := NewMemberStore(path)
	original := validAWSProfile()
	legacy := ManagedProfile{Name: original.Name, Enabled: true, ProfileYAML: FormatProfileFile(original)}
	if err := store.Save(MemberData{Profiles: []ManagedProfile{legacy}, ProfileAccess: []ProfileAccess{
		{ProfileName: original.Name, MemberID: "member-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	data, err := store.Load()
	if err != nil || len(data.Profiles) != 1 || data.Profiles[0].ID == "" {
		t.Fatalf("legacy profile = %+v, err = %v", data.Profiles, err)
	}
	id := data.Profiles[0].ID
	if _, err := store.SaveManagedProfile(original, managedProfileEditIdentity{}, nil); !errors.Is(err, errManagedProfileNameExists) {
		t.Fatalf("duplicate add: %v", err)
	}
	other := original
	other.Name = "other-profile"
	if _, err := store.SaveManagedProfile(other, managedProfileEditIdentity{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveManagedProfile(other, managedProfileEditIdentity{ID: id}, nil); !errors.Is(err, errManagedProfileNameExists) {
		t.Fatalf("duplicate rename: %v", err)
	}
	updated := original
	updated.Name = "renamed-profile"
	record, err := store.SaveManagedProfile(updated, managedProfileEditIdentity{ID: id}, nil)
	if err != nil || record.ID != id || record.Name != updated.Name {
		t.Fatalf("edit = %+v, err = %v", record, err)
	}
	reopened := NewMemberStore(path)
	data, err = reopened.Load()
	if err != nil || len(data.Profiles) != 2 || len(data.ProfileAccess) != 1 ||
		data.ProfileAccess[0].ProfileName != updated.Name || data.ProfileAccess[0].MemberID != "member-1" {
		t.Fatalf("reopened profiles = %+v, grants = %+v, err = %v", data.Profiles, data.ProfileAccess, err)
	}
	if _, err := reopened.SaveManagedProfile(updated, managedProfileEditIdentity{ID: id}, nil); err != nil {
		t.Fatalf("edit by ID after reopening: %v", err)
	}
	if _, err := reopened.SaveManagedProfile(updated, managedProfileEditIdentity{ID: "missing"}, nil); !errors.Is(err, errManagedProfileMissing) {
		t.Fatalf("stale edit: %v", err)
	}
}
