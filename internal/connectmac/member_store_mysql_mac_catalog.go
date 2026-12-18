package connectmac

import (
	"context"
	"encoding/json"
	"time"
)

const mysqlMacCatalogTable = `CREATE TABLE IF NOT EXISTS cm_mac_catalog (
	aws_profile VARCHAR(128) NOT NULL,
	region VARCHAR(64) NOT NULL,
	success_day CHAR(10) NOT NULL DEFAULT '',
	attempted_at VARCHAR(32) NOT NULL DEFAULT '',
	last_error TEXT NULL,
	snapshot JSON NULL,
	PRIMARY KEY (aws_profile, region)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`

type macCatalogRecord struct {
	macCatalogSource
	AttemptedAt string              `json:"attempted_at"`
	Error       string              `json:"error"`
	Snapshot    *macCatalogSnapshot `json:"snapshot"`
}

func (s MySQLMemberStore) refreshMacCatalog(ctx context.Context, source macCatalogSource, day string, now time.Time, fetch func(context.Context, macCatalogSource, time.Time) (macCatalogSnapshot, error)) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize refreshes for this source across web processes. Readers continue
	// seeing the previous committed snapshot while AWS requests are in flight.
	if _, err := tx.ExecContext(ctx, `INSERT INTO cm_mac_catalog (aws_profile, region) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE aws_profile = VALUES(aws_profile)`, source.Profile, source.Region); err != nil {
		return err
	}
	var successDay string
	if err := tx.QueryRowContext(ctx, `SELECT success_day FROM cm_mac_catalog WHERE aws_profile = ? AND region = ? FOR UPDATE`,
		source.Profile, source.Region).Scan(&successDay); err != nil {
		return err
	}
	if successDay >= day {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	snapshot, fetchErr := fetch(fetchCtx, source, now)
	cancel()
	attemptedAt := now.UTC().Format(time.RFC3339)
	if fetchErr != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE cm_mac_catalog SET attempted_at = ?, last_error = ?
			WHERE aws_profile = ? AND region = ?`, attemptedAt, fetchErr.Error(), source.Profile, source.Region); err != nil {
			return err
		}
	} else {
		data, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cm_mac_catalog SET attempted_at = ?, last_error = NULL, success_day = ?, snapshot = ?
			WHERE aws_profile = ? AND region = ?`, attemptedAt, day, data, source.Profile, source.Region); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return fetchErr
}

func (s MySQLMemberStore) listMacCatalog(ctx context.Context) ([]macCatalogRecord, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT aws_profile, region, attempted_at, COALESCE(last_error, ''), snapshot
		FROM cm_mac_catalog ORDER BY region, aws_profile`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make([]macCatalogRecord, 0)
	for rows.Next() {
		var record macCatalogRecord
		var data []byte
		if err := rows.Scan(&record.Profile, &record.Region, &record.AttemptedAt, &record.Error, &data); err != nil {
			return nil, err
		}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &record.Snapshot); err != nil {
				return nil, err
			}
		}
		records = append(records, record)
	}
	return records, rows.Err()
}
