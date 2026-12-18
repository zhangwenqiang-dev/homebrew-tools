package connectmac

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const mysqlEIPOccupancyTable = `CREATE TABLE IF NOT EXISTS cm_aws_eip_occupancy (
	account_id VARCHAR(32) NOT NULL,
	region VARCHAR(64) NOT NULL,
	allocation_id VARCHAR(64) NOT NULL,
	host_id VARCHAR(64) NOT NULL DEFAULT '',
	allocation_token VARCHAR(64) NOT NULL DEFAULT '',
	releasing BOOLEAN NOT NULL DEFAULT FALSE,
	updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
	PRIMARY KEY (account_id, region, allocation_id)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`

type awsEIPKey struct {
	Account, Region, AllocationID string
}

func (key awsEIPKey) lockName() string {
	sum := sha256.Sum256([]byte("cm:eip\x00" + key.Account + "\x00" + key.Region + "\x00" + key.AllocationID))
	return hex.EncodeToString(sum[:])
}

type awsEIPOccupancy struct {
	HostID, AllocationToken string
	Releasing               bool
}

type awsEIPGuard interface {
	load(context.Context) (awsEIPOccupancy, error)
	save(context.Context, awsEIPOccupancy) error
	close()
}

type mysqlEIPGuard struct {
	db   *sql.DB
	conn *sql.Conn
	key  awsEIPKey
}

func (s MySQLMemberStore) lockAWSEIP(ctx context.Context, key awsEIPKey) (awsEIPGuard, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	var acquired sql.NullInt64
	if err = conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", key.lockName()).Scan(&acquired); err != nil || acquired.Int64 != 1 {
		conn.Close()
		db.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("another AWS Mac operation holds the lock for EIP %s", key.AllocationID)
	}
	return &mysqlEIPGuard{db: db, conn: conn, key: key}, nil
}

func (g *mysqlEIPGuard) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var released sql.NullInt64
	_ = g.conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", g.key.lockName()).Scan(&released)
	_ = g.conn.Close()
	_ = g.db.Close()
}

const eipOccupancySelect = `SELECT host_id, allocation_token, releasing
	FROM cm_aws_eip_occupancy WHERE account_id = ? AND region = ? AND allocation_id = ?`

func scanEIPOccupancy(row *sql.Row) (awsEIPOccupancy, error) {
	var record awsEIPOccupancy
	err := row.Scan(&record.HostID, &record.AllocationToken, &record.Releasing)
	if errors.Is(err, sql.ErrNoRows) {
		return awsEIPOccupancy{}, nil
	}
	return record, err
}

func (s MySQLMemberStore) readAWSEIP(ctx context.Context, key awsEIPKey) (awsEIPOccupancy, error) {
	db, err := s.open()
	if err != nil {
		return awsEIPOccupancy{}, err
	}
	defer db.Close()
	return scanEIPOccupancy(db.QueryRowContext(ctx, eipOccupancySelect, key.Account, key.Region, key.AllocationID))
}

func (g *mysqlEIPGuard) load(ctx context.Context) (awsEIPOccupancy, error) {
	return scanEIPOccupancy(g.conn.QueryRowContext(ctx, eipOccupancySelect, g.key.Account, g.key.Region, g.key.AllocationID))
}

func (g *mysqlEIPGuard) save(ctx context.Context, value awsEIPOccupancy) error {
	if value == (awsEIPOccupancy{}) {
		_, err := g.conn.ExecContext(ctx, `DELETE FROM cm_aws_eip_occupancy
			WHERE account_id = ? AND region = ? AND allocation_id = ?`,
			g.key.Account, g.key.Region, g.key.AllocationID)
		return err
	}
	_, err := g.conn.ExecContext(ctx, `INSERT INTO cm_aws_eip_occupancy
		(account_id, region, allocation_id, host_id, allocation_token, releasing) VALUES (?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE host_id = VALUES(host_id), allocation_token = VALUES(allocation_token), releasing = VALUES(releasing)`,
		g.key.Account, g.key.Region, g.key.AllocationID, value.HostID, value.AllocationToken, value.Releasing)
	return err
}
