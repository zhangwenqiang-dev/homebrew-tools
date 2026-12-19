package connectmac

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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
	unregistered, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if sources := awsCatalogSources(unregistered); len(sources) != 0 {
		t.Fatalf("CM Profile alone must not register a catalog source: %v", sources)
	}
	entry := macCatalogSource{Profile: "cm-user", Region: "us-west-2"}
	for i := 0; i < 2; i++ {
		_, added, err := store.AddAWSProfileSource(entry)
		if err != nil {
			t.Fatal(err)
		}
		if (added.ID != "") != (i == 0) || (i == 0 && added.scope() != entry) {
			t.Fatalf("attempt %d: unexpected new source %+v", i, added)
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
	want := []macCatalogSource{entry}
	if len(data.AWSProfiles) != 1 || data.AWSProfiles[0].ID == "" || !slices.Equal(awsCatalogSources(data), want) {
		t.Fatalf("configured AWS Profiles = %v, catalog sources = %v", data.AWSProfiles, awsCatalogSources(data))
	}
}

func TestAWSProfileRegistryEditAndDelete(t *testing.T) {
	store := NewMemberStore(filepath.Join(t.TempDir(), "members.json"))
	original := macCatalogSource{Profile: "old", Region: "us-west-2"}
	replacement := macCatalogSource{Profile: "new", Region: "us-east-1"}
	registered, _, err := store.AddAWSProfileSource(original)
	if err != nil {
		t.Fatal(err)
	}
	original.ID = registered[0].ID
	if _, _, err := store.AddAWSProfileSource(replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChangeAWSProfileSource(original, &replacement); !errors.Is(err, errAWSProfileSourceExists) {
		t.Fatalf("duplicate replacement: %v", err)
	}
	if _, err := store.ChangeAWSProfileSource(replacement, nil); err != nil {
		t.Fatal(err)
	}
	sources, err := store.ChangeAWSProfileSource(original, &replacement)
	if err != nil || len(sources) != 1 || sources[0].scope() != replacement || sources[0].ID != original.ID {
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

func TestManagedProfileReferencesAWSRegistryID(t *testing.T) {
	store := NewMemberStore(filepath.Join(t.TempDir(), "members.json"))
	scope := macCatalogSource{Profile: "registry-account", Region: "us-west-2"}
	sources, _, err := store.AddAWSProfileSource(scope)
	if err != nil {
		t.Fatal(err)
	}
	profile := validAWSProfile()
	profile.AWS.Profile, profile.AWS.Region = "", ""
	profile.AWS.ProfileSourceID = sources[0].ID
	record, err := store.UpsertManagedProfile(profile)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := ParseSingleProfileYAML(record.ProfileYAML)
	if err != nil || raw.AWS.ProfileSourceID != sources[0].ID || raw.AWS.Profile != "" || raw.AWS.Region != "" {
		t.Fatalf("persisted profile = %+v, err = %v", raw.AWS, err)
	}
	records, err := store.ListManagedProfiles("")
	if err != nil || len(records) != 1 {
		t.Fatalf("managed records = %v, err = %v", records, err)
	}
	resolved, err := ParseSingleProfileYAML(records[0].ProfileYAML)
	if err != nil || resolved.AWS.Profile != scope.Profile || resolved.AWS.Region != scope.Region ||
		resolved.AWS.ElasticIPAllocationID != profile.AWS.ElasticIPAllocationID {
		t.Fatalf("resolved profile = %+v, err = %v", resolved.AWS, err)
	}
	if _, err := store.ChangeAWSProfileSource(sources[0], nil); !errors.Is(err, errAWSProfileSourceInUse) {
		t.Fatalf("deleting a referenced primary key: %v", err)
	}
	profile.AWS.Region = "us-east-1"
	if _, err := store.UpsertManagedProfile(profile); err == nil {
		t.Fatal("stored configuration must not silently change the scope submitted by an editor")
	}
	profile.AWS.ProfileSourceID = "missing"
	if _, err := store.UpsertManagedProfile(profile); !errors.Is(err, errManagedAWSProfileSourceMissing) {
		t.Fatalf("nonexistent primary key: %v", err)
	}
}

func TestAWSProfileRegistryRequiresAdministrator(t *testing.T) {
	app, handler, admin, operator := newWebTransferTestApp(t)
	const path = "/api/aws/profiles"
	const body = `{"profile":"test-source","region":"us-west-2"}`
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		anonymous := httptest.NewRecorder()
		handler.ServeHTTP(anonymous, httptest.NewRequest(method, path, strings.NewReader(body)))
		if anonymous.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s status = %d", method, anonymous.Code)
		}
		denied := serveWebTransfer(t, &app, handler, operator, method, path, body)
		if denied.Code != http.StatusUnauthorized {
			t.Fatalf("operator %s status = %d", method, denied.Code)
		}
	}
	if rec := serveWebTransfer(t, &app, handler, admin, http.MethodPost, path, body); rec.Code != http.StatusOK {
		t.Fatalf("admin POST status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec := serveWebTransfer(t, &app, handler, admin, http.MethodGet, path, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "test-source") {
		t.Fatalf("admin GET status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestWebManagedProfileGeneratesNameFromRegisteredSource(t *testing.T) {
	app, handler, admin, _ := newWebTransferTestApp(t)
	sources, _, err := app.MemberStore.AddAWSProfileSource(macCatalogSource{Profile: "cm-user", Region: "us-west-2"})
	if err != nil {
		t.Fatal(err)
	}
	profile := validAWSProfile()
	profile.Name = "manually-entered"
	profile.AWS.Profile, profile.AWS.Region = "", ""
	profile.AWS.ProfileSourceID = sources[0].ID
	profile.AWS.AccountEmail = "Carl.Gaby@example.com"
	save := func(id string) *httptest.ResponseRecorder {
		return serveWebTransfer(t, &app, handler, admin, http.MethodPost, "/api/managed-profile/save",
			mustJSON(t, map[string]string{"profile_yaml": FormatProfileFile(profile), "profile_id": id}))
	}
	if rec := save(""); rec.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec := save(""); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d, body = %s", rec.Code, rec.Body.String())
	}
	records, err := app.MemberStore.ListManagedProfiles("")
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Name == "carl-gaby-usw2" {
			profile.Name = "different-manual-name"
			if rec := save(record.ID); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "carl-gaby-usw2") {
				t.Fatalf("edit status = %d, body = %s", rec.Code, rec.Body.String())
			}
			return
		}
	}
	t.Fatalf("generated name missing from records")
}

func TestLegacyAWSProfileSourcesBackfillPreservesManagedProfiles(t *testing.T) {
	store := NewMemberStore(filepath.Join(t.TempDir(), "members.json"))
	newScope := macCatalogSource{Profile: "eonebill", Region: "us-east-1"}
	_, added, err := store.AddAWSProfileSource(newScope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMember("Member", "member@example.com", "operator"); err != nil {
		t.Fatal(err)
	}
	legacy := validAWSProfile()
	legacy.Name, legacy.AWS.Profile, legacy.AWS.Region = "existing-east", "cm-user", "us-east-1"
	first, err := store.UpsertManagedProfile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AssignProfileAccess(first.Name, "member@example.com"); err != nil {
		t.Fatal(err)
	}
	legacy.Name, legacy.AWS.Region = "existing-west", "us-west-2"
	if _, err := store.UpsertManagedProfile(legacy); err != nil {
		t.Fatal(err)
	}
	legacy.Name = "same-scope"
	if _, err := store.UpsertManagedProfile(legacy); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	app := App{MemberStore: store}
	var previous []macCatalogSource
	for attempt := 0; attempt < 2; attempt++ {
		if err := app.migrateLegacyAWSProfileSources(); err != nil {
			t.Fatal(err)
		}
		data, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		sources := awsCenterProfiles(data)
		if len(sources) != 3 || sources[2] != added || !slices.Equal(data.Profiles, before.Profiles) ||
			!slices.Equal(data.ProfileAccess, before.ProfileAccess) {
			t.Fatalf("migration must add both legacy regions and preserve profiles and access: %v", sources)
		}
		if attempt > 0 && !slices.Equal(sources, previous) {
			t.Fatalf("migration must preserve source IDs: %v", sources)
		}
		previous = sources
		resolved, err := resolveManagedAWSProfile(data, first)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := ParseSingleProfileYAML(resolved.ProfileYAML)
		if err != nil {
			t.Fatal(err)
		}
		if profile.AWS.ProfileSourceID != sources[0].ID || profile.AWS.Region != "us-east-1" ||
			profile.AWS.ElasticIPAllocationID != legacy.AWS.ElasticIPAllocationID {
			t.Fatalf("migration changed effective profile configuration: %+v", profile.AWS)
		}
	}
}
