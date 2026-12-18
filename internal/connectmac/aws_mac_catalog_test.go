package connectmac

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestMacCatalogImageVersionAndDeprecation(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	image := ec2types.Image{
		ImageId: aws.String("ami-test"), Name: aws.String("amzn-ec2-macos-27.2.1-20261114-012310-arm64"),
		Architecture: "arm64_mac", State: ec2types.ImageStateAvailable,
	}
	entry, ok := macCatalogImageFromEC2(image, now)
	if !ok || entry.Version != "27.2.1" || entry.Architecture != "arm64_mac" {
		t.Fatalf("unexpected catalog image: %+v", entry)
	}
	image.DeprecationTime = aws.String(now.Format(time.RFC3339))
	if _, ok := macCatalogImageFromEC2(image, now); ok {
		t.Fatal("deprecated AMI appeared in catalog")
	}
	if compareMacImageVersions("26.10", "26.9.1") <= 0 {
		t.Fatal("version components must sort numerically")
	}
}

func TestMacCatalogNextMidnight(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 59, 59, 0, time.UTC)
	want := now.Add(time.Second)
	if got := nextMacCatalogRefresh(now); !got.Equal(want) {
		t.Fatalf("next refresh = %s, want %s", got, want)
	}
	if got := nextMacCatalogRefresh(want); !got.Equal(want.Add(24 * time.Hour)) {
		t.Fatalf("refresh at midnight repeated: %s", got)
	}
}

func TestMacCatalogRefreshKeepsSnapshotOnFailure(t *testing.T) {
	for _, sameDay := range []bool{false, true} {
		name := "failed fetch preserves previous snapshot"
		if sameDay {
			name = "already published today skips AWS"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			store := MySQLMemberStore{openDB: func() (*sql.DB, error) { return db, nil }}
			day := "2026-12-18"
			successDay := "2026-12-17"
			now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
			mock.ExpectBegin()
			mock.ExpectExec("INSERT INTO cm_mac_catalog").WithArgs("cm-user", "us-west-2").WillReturnResult(sqlmock.NewResult(0, 1))
			if sameDay {
				successDay = day
			}
			mock.ExpectQuery("SELECT success_day FROM cm_mac_catalog").WithArgs("cm-user", "us-west-2").
				WillReturnRows(sqlmock.NewRows([]string{"success_day"}).AddRow(successDay))
			fetchErr := errors.New("aws unavailable")
			if sameDay {
				mock.ExpectRollback()
			} else {
				mock.ExpectExec("UPDATE cm_mac_catalog SET attempted_at = \\?, last_error = \\?").
					WithArgs(now.Format(time.RFC3339), fetchErr.Error(), "cm-user", "us-west-2").
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			}
			mock.ExpectClose()
			err = store.refreshMacCatalog(context.Background(), macCatalogSource{Profile: "cm-user", Region: "us-west-2"}, day, now,
				func(context.Context, macCatalogSource, time.Time) (macCatalogSnapshot, error) {
					if sameDay {
						t.Error("AWS fetch repeated after a successful refresh")
					}
					return macCatalogSnapshot{}, fetchErr
				})
			if sameDay && err != nil || !sameDay && !errors.Is(err, fetchErr) {
				t.Fatalf("refresh returned %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMacCatalogReadOnlyAWS(t *testing.T) {
	if os.Getenv("CM_TEST_LIVE_MAC_CATALOG") != "1" {
		t.Skip("live AWS read-only check is opt-in")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	snapshot, err := fetchMacCatalog(ctx, macCatalogSource{Profile: os.Getenv("AWS_PROFILE"), Region: "us-west-2"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.PricingError != "" {
		t.Fatal(snapshot.PricingError)
	}
	t.Logf("Oregon catalog: %d official AMIs, %d offered host families", len(snapshot.Images), len(snapshot.Hosts))
	for _, host := range snapshot.Hosts {
		t.Logf("%s zones=%v minimum=%q USD/hour=%g", host.InstanceType, host.ZoneIDs, host.MinVersion, host.USDPerHour)
		if host.InstanceType == "mac2.metal" && host.USDPerHour > 0 {
			return
		}
	}
	t.Fatal("Oregon mac2 Dedicated Host has no price")
}

type readyMacAMITestClient struct {
	AWSClient
	lookedUp string
}

func (c *readyMacAMITestClient) macOSVersionForAMI(_ context.Context, imageID string) string {
	c.lookedUp = imageID
	return "27.2.1"
}

func TestReadyMacOSVersionUsesEIPBoundInstanceAMI(t *testing.T) {
	client := &readyMacAMITestClient{}
	service := AWSService{NewClient: func(context.Context, MacPlan) (AWSClient, error) { return client, nil }}
	status := AWSStatus{
		ElasticIP: ElasticIP{InstanceID: "i-bound"},
		Instances: []InstanceStatus{
			{InstanceID: "i-other", ImageID: "ami-other", State: "running", SystemStatus: "ok", InstanceStatusCheck: "ok"},
			{InstanceID: "i-bound", ImageID: "ami-actual", State: "running", SystemStatus: "ok", InstanceStatusCheck: "ok"},
		},
	}
	version := service.readyMacOSVersion(context.Background(), MacPlan{SelectedAMI: "ami-preview"}, status)
	if version != "27.2.1" || client.lookedUp != "ami-actual" {
		t.Fatalf("version = %q, AMI queried = %q", version, client.lookedUp)
	}
}

func TestMaxXcodeForMacOS(t *testing.T) {
	for _, tc := range []struct{ macOS, want string }{
		{"27.2.1", "27.3"}, {"26.7.3", "27.3"}, {"26.6", "27.3"},
		{"26.5.2", "26.6"}, {"26.2", "26.6"}, {"26.1", "26.3"},
		{"15.8.3", "26.3"}, {"15.5", "16.4"}, {"15.2", "16.3"},
		{"14.8.9", "16.2"}, {"14.4", "15.4"}, {"13.7.8", "15.2"},
		{"12.7.6", "14.2"}, {"", ""}, {"28.0", ""},
	} {
		if got := maxXcodeForMacOS(tc.macOS); got != tc.want {
			t.Errorf("macOS %q: maximum Xcode = %q, want %q", tc.macOS, got, tc.want)
		}
	}
}
