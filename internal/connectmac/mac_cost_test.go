package connectmac

import (
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMacCostsOnlyGrantedAdministrator(t *testing.T) {
	app, handler, owner, operator := newWebTransferTestApp(t)
	other, err := app.MemberStore.AddMember("Other admin", "other-admin@example.com", "admin")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CM_MAC_COST_MEMBER_ID", owner.ID)
	for _, member := range []Member{owner, other, operator, {}} {
		t.Run(member.Email, func(t *testing.T) {
			response := serveWebTransfer(t, &app, handler, member, http.MethodGet, "/api/aws/mac-costs?profile=shared", "")
			want := http.StatusForbidden
			if member.ID == owner.ID {
				want = http.StatusServiceUnavailable // The fixture intentionally uses the file store.
			}
			if response.Code != want {
				t.Fatalf("cost endpoint status = %d, want %d: %s", response.Code, want, response.Body.String())
			}
			me := serveWebTransfer(t, &app, handler, member, http.MethodGet, "/api/auth/me", "")
			if got := strings.Contains(me.Body.String(), `"can_view_mac_costs":true`); got != (member.ID == owner.ID) {
				t.Fatalf("auth grant = %t for %s: %s", got, member.Email, me.Body.String())
			}
		})
	}
}

func TestMacCostsProtectCredentialsAndEventPrices(t *testing.T) {
	app, handler, owner, operator := newWebTransferTestApp(t)
	other, err := app.MemberStore.AddMember("Other admin", "other-admin@example.com", "admin")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CM_MAC_COST_MEMBER_ID", owner.ID)
	for _, route := range []string{"/api/member/password", "/api/member/token", "/api/member/update"} {
		body := `{"email":"` + owner.Email + `","original_email":"` + owner.Email + `","action":"generate"}`
		response := serveWebTransfer(t, &app, handler, other, http.MethodPost, route, body)
		if response.Code != http.StatusForbidden {
			t.Fatalf("%s allowed managing cost owner's credentials: %d", route, response.Code)
		}
	}
	job, err := app.JobManager.Create(Job{Type: "aws-open", Profile: "shared", Status: JobStatusSuccess})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(job.Log, []byte("aws_open phase=allocate_host macos=27.2.1 usd_per_hour=0.65\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recordWebEventFixture(t, &app, OperationEvent{
		ID: "priced-open", Action: "aws.open.previewed", Profile: "shared", Status: "success",
		Message: "aws_open phase=allocate_host macos=27.2.1 usd_per_hour=0.65",
	})
	for _, member := range []Member{owner, other, operator} {
		logResponse := serveWebTransfer(t, &app, handler, member, http.MethodGet, "/api/job/log?id="+job.ID, "")
		if logResponse.Code != http.StatusOK || !strings.Contains(logResponse.Body.String(), "macos=27.2.1") ||
			strings.Contains(logResponse.Body.String(), "usd_per_hour=0.65") != (member.ID == owner.ID) {
			t.Fatalf("job log price visibility for %s: %d %s", member.Email, logResponse.Code, logResponse.Body.String())
		}
		response := serveWebTransfer(t, &app, handler, member, http.MethodGet, "/api/events?profile=shared", "")
		body := response.Body.String()
		if response.Code != http.StatusOK || !strings.Contains(body, "macos=27.2.1") ||
			strings.Contains(body, "usd_per_hour=0.65") != (member.ID == owner.ID) {
			t.Fatalf("event price visibility for %s: %d %s", member.Email, response.Code, body)
		}
	}
}

func TestHideMacPricesRetainsPreviewCandidatesAndLogContext(t *testing.T) {
	attempt := AWSCreateAttempt{AvailabilityZoneID: "usw2-az1", InstanceType: "mac2.metal",
		MacOSVersion: "27.2.1", AMI: "ami-0757e91d0dc552649", USDPerHour: .65,
		SubnetID: "subnet-08439e464d3e391a9", CatalogToken: strings.Repeat("a", 64)}
	table := FormatAWSCreateCandidates([]AWSCreateAttempt{attempt})
	log := "aws_open phase=allocate_host macos=27.2.1 ami=ami-0757e91d0dc552649 usd_per_hour=0.65 eip_allocation=eipalloc-abc\n"
	for _, original := range []string{table + log, strings.ReplaceAll(table, "\n", " ") + log} {
		got := hideMacPrices(original)
		if strings.Contains(got, "0.65") || strings.Contains(got, "USD/HOUR") || strings.Contains(got, "usd_per_hour") {
			t.Fatalf("price leaked: %s", got)
		}
		for _, want := range []string{attempt.InstanceType, attempt.AMI, attempt.MacOSVersion, attempt.CatalogToken, "eip_allocation=eipalloc-abc"} {
			if !strings.Contains(got, want) {
				t.Fatalf("lost %q in %s", want, got)
			}
		}
	}
}

func TestMacEstimatedUSDUsesMinimumAllocation(t *testing.T) {
	for hours, want := range map[int]float64{1: 15.60, 24: 15.60, 48: 31.20} {
		if got := macEstimatedUSD(.65, time.Duration(hours)*time.Hour); math.Abs(got-want) > 1e-9 {
			t.Errorf("hours=%d: estimated cost=%f, want %f", hours, got, want)
		}
	}
}
