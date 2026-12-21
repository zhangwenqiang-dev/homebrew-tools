package connectmac

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebOpenCreator(t *testing.T) {
	for _, role := range []string{"admin", "operator"} {
		t.Run(role, func(t *testing.T) {
			dir := t.TempDir()
			config := writeConfig(t, dir, writeSSHKey(t, 0600))
			var out, stderr bytes.Buffer
			app := testApp(&out, &stderr, dir)
			req := httptest.NewRequest(http.MethodPost, "/api/aws/open", strings.NewReader(`{"profile":"xcode-vnc","confirm":true,"background":true,"owner_email":"other@example.com"}`))
			addWebAuth(t, &app, req, role)
			if _, err := app.MemberStore.AddMember("Other", "other@example.com", "operator"); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			app.newWebHandler(config).ServeHTTP(rec, req)
			job, err := app.JobManager.Load("aws-open-xcode-vnc-20260701123045")
			if err != nil {
				t.Fatalf("%v %s", err, rec.Body.String())
			}
			want := "other@example.com"
			if role == "operator" {
				want = "admin@example.com"
			}
			if job.ActorName != "Test Admin" || job.LifecycleOwnerEmail != want {
				t.Fatalf("actor=%q owner=%q", job.ActorName, job.LifecycleOwnerEmail)
			}
			for _, pair := range jobCorrelationEnvironment(job) {
				k, v, _ := strings.Cut(pair, "=")
				t.Setenv(k, v)
			}
			cfg, err := LoadConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			p := cfg.Profiles["xcode-vnc"]
			if role == "admin" {
				p.AWS.Creator = "Legacy"
			} else {
				p.AWS.Creator = ""
			}
			cfg.Profiles[p.Name] = p
			var creator string
			app.AWSService.NewClient = func(_ context.Context, plan MacPlan) (AWSClient, error) {
				for _, tag := range plan.Tags {
					if tag.Key == "cm-creator" {
						creator = tag.Value
					}
				}
				return nil, errors.New("mock stop")
			}
			app.runAWSProfileCommand(context.Background(), cfg, "open", p.Name, true, "", false, false, false, config)
			if creator != "Test Admin" || cfg.Profiles[p.Name].AWS.Creator != p.AWS.Creator {
				t.Fatalf("creator=%q stderr=%s", creator, stderr.String())
			}
		})
	}
}

func TestWebOpenCreatorForeground(t *testing.T) {
	dir := t.TempDir()
	config := writeConfig(t, dir, writeSSHKey(t, 0600))
	var out, stderr bytes.Buffer
	app := testApp(&out, &stderr, dir)
	req := httptest.NewRequest(http.MethodPost, "/api/aws/open", strings.NewReader(`{"profile":"xcode-vnc","confirm":true,"owner_email":"other@example.com"}`))
	addWebAuth(t, &app, req, "admin")
	if _, err := app.MemberStore.AddMember("Other", "other@example.com", "operator"); err != nil {
		t.Fatal(err)
	}
	var creator string
	app.AWSService.NewClient = func(_ context.Context, plan MacPlan) (AWSClient, error) {
		for _, tag := range plan.Tags {
			if tag.Key == "cm-creator" {
				creator = tag.Value
			}
		}
		return nil, errors.New("mock stop")
	}
	rec := httptest.NewRecorder()
	app.newWebHandler(config).ServeHTTP(rec, req)
	if creator != "Test Admin" {
		t.Fatalf("creator=%q response=%s", creator, rec.Body.String())
	}
}
