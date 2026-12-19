package connectmac

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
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

func TestManagedProfileBindingChangesRequireResourceClearance(t *testing.T) {
	profile := validAWSProfile()
	for _, tc := range []struct {
		name      string
		status    AWSStatus
		job       Job
		reminder  ReleaseReminder
		verifyErr error
		want      error
	}{
		{name: "host still allocated", status: AWSStatus{Hosts: []DedicatedHostStatus{{HostID: "h-in-use", State: "available"}}}, want: errManagedProfileAWSInUse},
		{name: "EC2 running", status: AWSStatus{Instances: []InstanceStatus{{InstanceID: "i-in-use", State: "running"}}}, want: errManagedProfileAWSInUse},
		{name: "release deferred", job: Job{Type: "aws-destroy", Status: JobStatusDeferred, LifecycleState: JobLifecycleWaiting}, want: errManagedProfileAWSInUse},
		{name: "open queued", job: Job{Type: "aws-open", Status: JobStatusStarting}, want: errManagedProfileAWSInUse},
		{name: "release accepted but still reconciling", reminder: ReleaseReminder{AutoReleaseAcceptedAt: "2026-12-19T00:00:00Z"}, want: errManagedProfileAWSInUse},
		{name: "AWS lookup failed", verifyErr: errors.New("description unavailable"), want: errManagedProfileAWSCheck},
		{name: "released", status: AWSStatus{Hosts: []DedicatedHostStatus{{HostID: "h-released", State: "released"}}, Instances: []InstanceStatus{{InstanceID: "i-ended", State: "terminated"}}},
			job: Job{Type: "aws-destroy", Status: JobStatusDeferred, LifecycleState: JobLifecycleFinalized}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			app := NewApp(io.Discard, io.Discard)
			app.MemberStore = NewMemberStore(filepath.Join(dir, "members.json"))
			app.JobManager = NewJobManager(filepath.Join(dir, "jobs"))
			client := &fakeAWSClient{status: tc.status}
			checks := 0
			app.AWSService = testAWSService(client)
			app.AWSService.NewClient = func(context.Context, MacPlan) (AWSClient, error) {
				checks++
				if tc.verifyErr != nil {
					return nil, tc.verifyErr
				}
				return client, nil
			}
			if tc.reminder.AutoReleaseAcceptedAt != "" {
				tc.reminder.ProfileName = profile.Name
				if err := app.MemberStore.Save(MemberData{Reminders: []ReleaseReminder{tc.reminder}}); err != nil {
					t.Fatal(err)
				}
			}
			record, err := app.MemberStore.UpsertManagedProfile(profile)
			if err != nil {
				t.Fatal(err)
			}
			if tc.job.Type != "" {
				tc.job.ID, tc.job.Profile = "test-job", profile.Name
				if err := app.JobManager.Save(tc.job); err != nil {
					t.Fatal(err)
				}
			}
			identity := managedProfileEditIdentity{ID: record.ID}
			updated := profile
			updated.Description = "metadata only"
			if _, err := app.saveWebManagedProfile(context.Background(), updated, identity); err != nil || checks != 0 {
				t.Fatalf("metadata-only save performed %d checks, err = %v", checks, err)
			}
			updated.AWS.AccountEmail = "new@example.test"
			updated.AWS.ElasticIPOwnerTag = AWSTagConfig{Key: "Apple", Value: updated.AWS.AccountEmail}
			updated.AWS.ElasticIPAllocationID = "eipalloc-new"
			updated.AWS.ResourceName = "new-resource"
			updated.AWS.Region = "us-east-1"
			if _, err := app.saveWebManagedProfile(context.Background(), updated, identity); !errors.Is(err, tc.want) {
				t.Fatalf("protected edit err = %v, want %v", err, tc.want)
			}
			records, err := app.MemberStore.ListManagedProfiles("")
			if err != nil || len(records) != 1 {
				t.Fatalf("managed profiles = %v, err = %v", records, err)
			}
			wantEmail := updated.AWS.AccountEmail
			if tc.want != nil {
				wantEmail = profile.AWS.AccountEmail
			}
			if records[0].AppleEmail != wantEmail || records[0].ID != record.ID {
				t.Fatalf("persisted record = %+v, want email %s and ID %s", records[0], wantEmail, record.ID)
			}
			for _, call := range client.calls {
				if strings.HasPrefix(call, "allocate:") || strings.HasPrefix(call, "terminate:") || strings.HasPrefix(call, "release:") {
					t.Fatalf("binding check called AWS mutation: %s", call)
				}
			}
		})
	}
}
