package connectmac

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Shanghai uses UTC+08:00 for the catalog's current business-day schedule.
var macCatalogZone = time.FixedZone("Asia/Shanghai", 8*60*60)

func nextMacCatalogRefresh(now time.Time) time.Time {
	local := now.In(macCatalogZone)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, macCatalogZone)
}

func (a App) runMacCatalogWorker(ctx context.Context) {
	store, ok := a.MemberStore.(MySQLMemberStore)
	if !ok || a.RemoteUserAPI {
		return
	}
	for {
		now := time.Now()
		a.refreshManagedMacCatalogs(ctx, store, now)
		timer := time.NewTimer(time.Until(nextMacCatalogRefresh(now)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a App) refreshManagedMacCatalogs(ctx context.Context, store MySQLMemberStore, now time.Time) {
	profiles, err := store.ListManagedProfiles("")
	if err != nil {
		fmt.Fprintf(a.Err, "Mac AMI catalog profiles: %v\n", err)
		return
	}
	day := now.In(macCatalogZone).Format(time.DateOnly)
	seen := make(map[macCatalogSource]bool)
	for _, record := range profiles {
		if ctx.Err() != nil {
			return
		}
		if !record.Enabled {
			continue
		}
		profile, err := ParseSingleProfileYAML(record.ProfileYAML)
		if err != nil {
			fmt.Fprintf(a.Err, "Mac AMI catalog profile %s: %v\n", record.Name, err)
			continue
		}
		source := macCatalogSource{Profile: strings.TrimSpace(profile.AWS.Profile), Region: strings.TrimSpace(profile.AWS.Region)}
		if source.Region == "" || seen[source] {
			continue
		}
		seen[source] = true
		refreshCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err = store.refreshMacCatalog(refreshCtx, source, day, now, fetchMacCatalog)
		cancel()
		if err != nil {
			fmt.Fprintf(a.Err, "Mac AMI catalog %s/%s: %v\n", source.Profile, source.Region, err)
		}
	}
}

func (a App) webMacCatalogHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		store, ok := a.MemberStore.(MySQLMemberStore)
		if !ok {
			writeWebError(w, http.StatusServiceUnavailable, "Mac AMI catalog requires the server MySQL store")
			return
		}
		records, err := store.listMacCatalog(r.Context())
		if err != nil {
			fmt.Fprintf(a.Err, "read Mac AMI catalog: %v\n", err)
			writeWebError(w, http.StatusInternalServerError, "could not read Mac AMI catalog")
			return
		}
		canViewPrice := a.webCanViewMacCosts(r)
		for _, record := range records {
			if record.Snapshot == nil {
				continue
			}
			if !canViewPrice {
				record.Snapshot.PricingError = ""
				for i := range record.Snapshot.Hosts {
					record.Snapshot.Hosts[i].USDPerHour = 0
				}
			}
			for i := range record.Snapshot.Images {
				image := &record.Snapshot.Images[i]
				image.MaxXcode = maxXcodeForMacOS(image.Version)
			}
		}
		w.Header().Set("Cache-Control", "private, no-store")
		writeWebJSON(w, webAPIResponse{OK: true, Data: map[string]interface{}{"catalogs": records}})
	}
}
