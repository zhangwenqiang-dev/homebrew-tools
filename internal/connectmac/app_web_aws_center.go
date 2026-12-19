package connectmac

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

var awsCenterRegion = regexp.MustCompile(`^[a-z]{2}(?:-[a-z][a-z0-9]*)+-[1-9][0-9]*$`)

var (
	errAWSProfileSourceInUse   = errors.New("该组合仍被 CM Profile 引用，请先解除引用")
	errAWSProfileSourceMissing = errors.New("该组合未在 AWS 中心登记，或已被修改")
	errAWSProfileSourceExists  = errors.New("目标 AWS Profile 和 Region 组合已存在")
)

func normalizeAWSProfileSource(source *macCatalogSource) bool {
	source.Profile = strings.TrimSpace(source.Profile)
	source.Region = strings.TrimSpace(source.Region)
	return len(source.Profile) <= 128 && !strings.ContainsFunc(source.Profile, unicode.IsControl) &&
		len(source.Region) <= 48 && awsCenterRegion.MatchString(source.Region)
}

func normalizeAWSProfileIDs(data *MemberData) {
	for index := range data.AWSProfiles {
		source := &data.AWSProfiles[index]
		if source.ID == "" {
			// Legacy registrations keep a stable identifier across read-only loads.
			source.ID = "legacy-" + base64.RawURLEncoding.EncodeToString([]byte(source.Profile+"\x00"+source.Region))
		}
	}
}

func (source macCatalogSource) scope() macCatalogSource {
	return macCatalogSource{Profile: source.Profile, Region: source.Region}
}

func awsCenterProfiles(data MemberData) []macCatalogSource {
	profiles := make([]macCatalogSource, 0, len(data.AWSProfiles))
	seen := make(map[macCatalogSource]struct{})
	for _, source := range data.AWSProfiles {
		if _, exists := seen[source.scope()]; source.Region == "" || exists {
			continue
		}
		seen[source.scope()] = struct{}{}
		profiles = append(profiles, source)
	}
	slices.SortFunc(profiles, func(a, b macCatalogSource) int {
		if order := strings.Compare(a.Profile, b.Profile); order != 0 {
			return order
		}
		return strings.Compare(a.Region, b.Region)
	})
	return profiles
}

func awsCatalogSources(data MemberData) []macCatalogSource {
	sources := awsCenterProfiles(data)
	for i := range sources {
		sources[i] = sources[i].scope()
	}
	return sources
}

func registeredAWSProfile(data MemberData, profile AWSConfig) (macCatalogSource, bool) {
	for _, source := range data.AWSProfiles {
		if profile.ProfileSourceID != "" {
			if source.ID == profile.ProfileSourceID {
				return source, true
			}
		} else if profile.Region != "" && source.Region == profile.Region && source.Profile == profile.Profile {
			return source, true
		}
	}
	return macCatalogSource{}, false
}

// Backfill the registry from saved CM Profiles that predate AWS center IDs.
func (a App) migrateLegacyAWSProfileSources() error {
	switch store := a.MemberStore.(type) {
	case MemberStore:
		unlock, err := store.lockMutation()
		if err != nil {
			return err
		}
		defer unlock()
		return backfillAWSProfileSources(store.unlocked())
	case MySQLMemberStore:
		defer store.lockMutation()()
		return backfillAWSProfileSources(store.unlocked())
	default:
		return nil
	}
}

func backfillAWSProfileSources(store memberDataStore) error {
	data, err := store.Load()
	if err != nil {
		return err
	}
	existing := make(map[macCatalogSource]bool, len(data.AWSProfiles))
	for _, source := range data.AWSProfiles {
		existing[source.scope()] = true
	}
	before := len(data.AWSProfiles)
	for _, record := range data.Profiles {
		profile, err := ParseSingleProfileYAML(record.ProfileYAML)
		if err != nil || profile.AWS.ProfileSourceID != "" {
			continue
		}
		source := macCatalogSource{Profile: profile.AWS.Profile, Region: profile.AWS.Region}
		if !normalizeAWSProfileSource(&source) || existing[source] {
			continue
		}
		data.AWSProfiles = append(data.AWSProfiles, source)
		existing[source] = true
	}
	if len(data.AWSProfiles) == before {
		return nil
	}
	normalizeAWSProfileIDs(&data)
	return store.Save(data)
}

func (a App) webAWSProfilesHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if a.RemoteUserAPI {
			writeWebError(w, http.StatusForbidden, "请通过 CM 服务端管理 AWS 中心")
			return
		}
		var sources []macCatalogSource
		var added macCatalogSource
		var err error
		switch r.Method {
		case http.MethodGet:
			var data MemberData
			data, err = a.MemberStore.Load()
			if err == nil {
				sources = awsCenterProfiles(data)
			}
		case http.MethodPost:
			var request struct {
				macCatalogSource
				Original *macCatalogSource `json:"original"`
				Delete   bool              `json:"delete"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			if err := decoder.Decode(&request); err != nil {
				writeWebError(w, http.StatusBadRequest, "无效的 AWS Profile 配置")
				return
			}
			if (request.Delete && request.Original == nil) ||
				(request.Original != nil && !normalizeAWSProfileSource(request.Original)) ||
				(!request.Delete && !normalizeAWSProfileSource(&request.macCatalogSource)) {
				writeWebError(w, http.StatusBadRequest, "请检查 AWS Profile 名称和 Region 格式")
				return
			}
			switch {
			case request.Delete:
				sources, err = a.MemberStore.ChangeAWSProfileSource(*request.Original, nil)
			case request.Original != nil:
				sources, err = a.MemberStore.ChangeAWSProfileSource(*request.Original, &request.macCatalogSource)
			default:
				sources, added, err = a.MemberStore.AddAWSProfileSource(request.macCatalogSource)
			}
		default:
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if errors.Is(err, errAWSProfileSourceInUse) || errors.Is(err, errAWSProfileSourceMissing) || errors.Is(err, errAWSProfileSourceExists) {
			writeWebError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, "无法读取或保存 AWS 中心配置")
			return
		}
		scanScheduled := false
		if store, ok := a.MemberStore.(MySQLMemberStore); ok && added.ID != "" {
			scanScheduled = true
			go a.refreshMacCatalogSource(context.Background(), store, added.scope(), time.Now())
		}
		writeWebJSON(w, webAPIResponse{OK: true, Data: map[string]interface{}{
			"sources": sources, "scan_scheduled": scanScheduled,
		}})
	}
}

func (s MemberStore) AddAWSProfileSource(source macCatalogSource) ([]macCatalogSource, macCatalogSource, error) {
	unlock, err := s.lockMutation()
	if err != nil {
		return nil, macCatalogSource{}, err
	}
	defer unlock()
	return addAWSProfileSourceInStore(s.unlocked(), source)
}

func (s MySQLMemberStore) AddAWSProfileSource(source macCatalogSource) ([]macCatalogSource, macCatalogSource, error) {
	defer s.lockMutation()()
	return addAWSProfileSourceInStore(s.unlocked(), source)
}

func addAWSProfileSourceInStore(store memberDataStore, source macCatalogSource) ([]macCatalogSource, macCatalogSource, error) {
	data, err := store.Load()
	if err != nil {
		return nil, macCatalogSource{}, err
	}
	if slices.Contains(awsCatalogSources(data), source.scope()) {
		return awsCenterProfiles(data), macCatalogSource{}, nil
	}
	id, err := randomToken(16)
	if err != nil {
		return nil, macCatalogSource{}, err
	}
	source.ID = "aws-" + id
	data.AWSProfiles = append(data.AWSProfiles, source)
	if err := store.Save(data); err != nil {
		return nil, macCatalogSource{}, err
	}
	return awsCenterProfiles(data), source, nil
}

func (s MemberStore) ChangeAWSProfileSource(original macCatalogSource, replacement *macCatalogSource) ([]macCatalogSource, error) {
	unlock, err := s.lockMutation()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return changeAWSProfileSourceInStore(s.unlocked(), original, replacement)
}

func (s MySQLMemberStore) ChangeAWSProfileSource(original macCatalogSource, replacement *macCatalogSource) ([]macCatalogSource, error) {
	defer s.lockMutation()()
	return changeAWSProfileSourceInStore(s.unlocked(), original, replacement)
}

func changeAWSProfileSourceInStore(store memberDataStore, original macCatalogSource, replacement *macCatalogSource) ([]macCatalogSource, error) {
	data, err := store.Load()
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(data.AWSProfiles, func(source macCatalogSource) bool {
		return source.scope() == original.scope() && (original.ID == "" || source.ID == original.ID)
	})
	if index < 0 {
		return nil, errAWSProfileSourceMissing
	}
	stored := data.AWSProfiles[index]
	if replacement != nil && replacement.scope() == stored.scope() {
		return awsCenterProfiles(data), nil
	}
	for _, record := range data.Profiles {
		profile, err := ParseSingleProfileYAML(record.ProfileYAML)
		source, found := registeredAWSProfile(data, profile.AWS)
		if err == nil && found && source.ID == stored.ID {
			return nil, errAWSProfileSourceInUse
		}
	}
	if replacement == nil {
		data.AWSProfiles = slices.Delete(data.AWSProfiles, index, index+1)
	} else {
		if slices.Contains(awsCatalogSources(data), replacement.scope()) {
			return nil, errAWSProfileSourceExists
		}
		updated := replacement.scope()
		updated.ID = stored.ID
		data.AWSProfiles[index] = updated
	}
	if err := store.Save(data); err != nil {
		return nil, err
	}
	return awsCenterProfiles(data), nil
}
