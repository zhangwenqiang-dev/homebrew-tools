package connectmac

import (
	"context"
	"database/sql"
	"errors"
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
