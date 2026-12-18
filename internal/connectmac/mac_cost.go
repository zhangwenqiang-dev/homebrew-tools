package connectmac

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// An empty grant configuration denies access, including to administrators.
func canViewMacCosts(member Member) bool {
	id := strings.TrimSpace(os.Getenv("CM_MAC_COST_MEMBER_ID"))
	return id != "" && member.ID == id && member.Enabled && member.Role == "admin"
}

func (a App) webCanViewMacCosts(r *http.Request) bool {
	member, ok := a.currentWebMember(r)
	return ok && canViewMacCosts(member)
}

// Other administrators cannot obtain credentials for the cost owner's account
// through the normal member administration routes.
func (a App) canManageMacCostAccount(r *http.Request, target string) bool {
	id := strings.TrimSpace(os.Getenv("CM_MAC_COST_MEMBER_ID"))
	if id == "" || a.webCanViewMacCosts(r) {
		return true
	}
	members, err := a.MemberStore.Load()
	if err != nil {
		return false
	}
	member, ok := findMemberByEmailOrUsername(members, target)
	return !ok || member.ID != id
}

var (
	macPriceField = regexp.MustCompile(`(?i)[ \t]*usd_per_hour=[^[:space:]]+`)
	macPriceCell  = regexp.MustCompile(`(?im)((?:^|[[:space:]])(?:ami-[a-f0-9]+|-)[ \t]+)(?:[0-9]+(?:\.[0-9]+)?(?:e[+-]?[0-9]+)?|-)([ \t]+(?:subnet-[a-f0-9]+|-)(?:[ \t]|$))`)
)

func hideMacPrices(text string) string {
	text = macPriceField.ReplaceAllString(text, "")
	text = macPriceCell.ReplaceAllString(text, "${1}-${2}")
	return strings.ReplaceAll(text, "USD/HOUR", "        ")
}

func hideJobMacPrices(job Job) Job {
	job.LastError = hideMacPrices(job.LastError)
	job.LifecycleError = hideMacPrices(job.LifecycleError)
	return job
}

const mysqlMacCostTable = `CREATE TABLE IF NOT EXISTS cm_aws_mac_cost (
	account_id VARCHAR(32) NOT NULL,
	region VARCHAR(64) NOT NULL,
	host_id VARCHAR(64) NOT NULL,
	allocation_id VARCHAR(64) NOT NULL,
	profile_name VARCHAR(191) NOT NULL,
	instance_type VARCHAR(64) NOT NULL,
	usd_per_hour DECIMAL(16,8) NOT NULL,
	allocated_at BIGINT NOT NULL,
	released_at BIGINT NULL,
	PRIMARY KEY (account_id, region, host_id),
	INDEX (profile_name, region, allocation_id, allocated_at)
) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`

type macCostLedger interface {
	recordMacCost(context.Context, MacPlan, AWSCreateAttempt, string, time.Time) error
	closeMacCost(context.Context, string, time.Time) error
}

func (g *mysqlEIPGuard) recordMacCost(ctx context.Context, plan MacPlan, attempt AWSCreateAttempt, hostID string, now time.Time) error {
	_, err := g.conn.ExecContext(ctx, `INSERT INTO cm_aws_mac_cost
		(account_id, region, host_id, allocation_id, profile_name, instance_type, usd_per_hour, allocated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE host_id = VALUES(host_id)`,
		g.key.Account, g.key.Region, hostID, g.key.AllocationID, plan.ProfileName, attempt.InstanceType, attempt.USDPerHour, now.Unix())
	return err
}

func (g *mysqlEIPGuard) closeMacCost(ctx context.Context, hostID string, now time.Time) error {
	_, err := g.conn.ExecContext(ctx, `UPDATE cm_aws_mac_cost SET released_at = ?
		WHERE account_id = ? AND region = ? AND host_id = ? AND released_at IS NULL`,
		now.Unix(), g.key.Account, g.key.Region, hostID)
	return err
}

type macCostEntry struct {
	HostID       string     `json:"host_id"`
	InstanceType string     `json:"instance_type"`
	USDPerHour   float64    `json:"usd_per_hour"`
	AllocatedAt  time.Time  `json:"allocated_at"`
	ReleasedAt   *time.Time `json:"released_at,omitempty"`
	EstimatedUSD *float64   `json:"estimated_usd,omitempty"`
}

type macCostSummary struct {
	Current  *macCostEntry  `json:"current,omitempty"`
	TotalUSD *float64       `json:"total_usd,omitempty"`
	Unpriced int            `json:"unpriced"`
	Entries  []macCostEntry `json:"entries"`
}

func macEstimatedUSD(rate float64, elapsed time.Duration) float64 {
	return rate * max(24, elapsed.Hours())
}

func (s MySQLMemberStore) macCostSummary(ctx context.Context, plan MacPlan, now time.Time) (macCostSummary, error) {
	db, err := s.open()
	if err != nil {
		return macCostSummary{}, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT host_id, instance_type, usd_per_hour, allocated_at, released_at
		FROM cm_aws_mac_cost WHERE profile_name = ? AND region = ? AND allocation_id = ?
		ORDER BY allocated_at DESC, host_id DESC`, plan.ProfileName, plan.Region, plan.ElasticIPAllocationID)
	if err != nil {
		return macCostSummary{}, err
	}
	defer rows.Close()
	summary := macCostSummary{Entries: []macCostEntry{}}
	var total float64
	var priced bool
	for rows.Next() {
		var entry macCostEntry
		var start int64
		var end sql.NullInt64
		if err := rows.Scan(&entry.HostID, &entry.InstanceType, &entry.USDPerHour, &start, &end); err != nil {
			return macCostSummary{}, err
		}
		entry.AllocatedAt = time.Unix(start, 0).UTC()
		finish := now
		if end.Valid {
			finish = time.Unix(end.Int64, 0).UTC()
			entry.ReleasedAt = &finish
		}
		if entry.USDPerHour > 0 {
			estimate := macEstimatedUSD(entry.USDPerHour, finish.Sub(entry.AllocatedAt))
			entry.EstimatedUSD = &estimate
			total += estimate
			priced = true
		} else {
			summary.Unpriced++
		}
		if !end.Valid && summary.Current == nil {
			summary.Current = &entry
		}
		summary.Entries = append(summary.Entries, entry)
	}
	if priced {
		summary.TotalUSD = &total
	}
	return summary, rows.Err()
}

func (a App) webMacCostsHandler(configPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !a.webCanViewMacCosts(r) {
			writeWebError(w, http.StatusForbidden, "Mac cost access is restricted")
			return
		}
		if r.Method != http.MethodGet {
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		store, ok := a.MemberStore.(MySQLMemberStore)
		if !ok {
			writeWebError(w, http.StatusServiceUnavailable, "Mac costs require the server MySQL store")
			return
		}
		cfg, err := a.loadWebConfig(r, configPath)
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, "could not load profiles")
			return
		}
		profile, err := resolveProfileRef(cfg, strings.TrimSpace(r.URL.Query().Get("profile")))
		if err != nil {
			writeWebError(w, http.StatusNotFound, "profile not found")
			return
		}
		now := time.Now()
		plan, err := BuildMacPlan(profile, now)
		if err != nil {
			writeWebError(w, http.StatusBadRequest, "profile has no valid Mac plan")
			return
		}
		summary, err := store.macCostSummary(r.Context(), plan, now)
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, "could not load Mac costs")
			return
		}
		writeWebJSON(w, webAPIResponse{OK: true, Data: summary})
	}
}
