package connectmac

import (
	"context"
	"fmt"
	"net/http"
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
	data, err := store.Load()
	if err != nil {
		fmt.Fprintf(a.Err, "Mac AMI catalog sources: %v\n", err)
		return
	}
	for _, source := range awsCatalogSources(data) {
		if ctx.Err() != nil {
			return
		}
		a.refreshMacCatalogSource(ctx, store, source, now)
	}
}

func (a App) refreshMacCatalogSource(ctx context.Context, store MySQLMemberStore, source macCatalogSource, now time.Time) {
	refreshCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	day := now.In(macCatalogZone).Format(time.DateOnly)
	if err := store.refreshMacCatalog(refreshCtx, source, day, now, fetchMacCatalog); err != nil {
		fmt.Fprintf(a.Err, "Mac AMI catalog %s/%s: %v\n", source.Profile, source.Region, err)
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
