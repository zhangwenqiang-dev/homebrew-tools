package connectmac

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var awsCenterRegion = regexp.MustCompile(`^[a-z]{2}(?:-[a-z][a-z0-9]*)+-[1-9][0-9]*$`)

func awsCatalogSources(data MemberData) []macCatalogSource {
	sources := make(map[macCatalogSource]struct{})
	for _, source := range data.AWSProfiles {
		if source.Region != "" {
			sources[source] = struct{}{}
		}
	}
	for _, record := range data.Profiles {
		if !record.Enabled {
			continue
		}
		profile, err := ParseSingleProfileYAML(record.ProfileYAML)
		if err != nil || strings.TrimSpace(profile.AWS.Region) == "" {
			continue
		}
		source := macCatalogSource{Profile: strings.TrimSpace(profile.AWS.Profile), Region: strings.TrimSpace(profile.AWS.Region)}
		sources[source] = struct{}{}
	}
	result := make([]macCatalogSource, 0, len(sources))
	for source := range sources {
		result = append(result, source)
	}
	slices.SortFunc(result, func(a, b macCatalogSource) int {
		if order := strings.Compare(a.Profile, b.Profile); order != 0 {
			return order
		}
		return strings.Compare(a.Region, b.Region)
	})
	return result
}

func (a App) webAWSProfilesHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if a.RemoteUserAPI {
			writeWebError(w, http.StatusForbidden, "请通过 CM 服务端管理 AWS 中心")
			return
		}
		var sources []macCatalogSource
		var err error
		switch r.Method {
		case http.MethodGet:
			var data MemberData
			data, err = a.MemberStore.Load()
			if err == nil {
				sources = awsCatalogSources(data)
			}
		case http.MethodPost:
			var source macCatalogSource
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			if err := decoder.Decode(&source); err != nil {
				writeWebError(w, http.StatusBadRequest, "无效的 AWS Profile 配置")
				return
			}
			source.Profile = strings.TrimSpace(source.Profile)
			source.Region = strings.TrimSpace(source.Region)
			if len(source.Profile) > 128 || strings.ContainsFunc(source.Profile, unicode.IsControl) ||
				len(source.Region) > 48 || !awsCenterRegion.MatchString(source.Region) {
				writeWebError(w, http.StatusBadRequest, "请检查 AWS Profile 名称和 Region 格式")
				return
			}
			sources, err = a.MemberStore.AddAWSProfileSource(source)
		default:
			writeWebError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, "无法读取或保存 AWS 中心配置")
			return
		}
		writeWebJSON(w, webAPIResponse{OK: true, Data: map[string]interface{}{"sources": sources}})
	}
}

func (s MemberStore) AddAWSProfileSource(source macCatalogSource) ([]macCatalogSource, error) {
	unlock, err := s.lockMutation()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return addAWSProfileSourceInStore(s.unlocked(), source)
}

func (s MySQLMemberStore) AddAWSProfileSource(source macCatalogSource) ([]macCatalogSource, error) {
	defer s.lockMutation()()
	return addAWSProfileSourceInStore(s.unlocked(), source)
}

func addAWSProfileSourceInStore(store memberDataStore, source macCatalogSource) ([]macCatalogSource, error) {
	data, err := store.Load()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(data.AWSProfiles, source) {
		data.AWSProfiles = append(data.AWSProfiles, source)
		if err := store.Save(data); err != nil {
			return nil, err
		}
	}
	return awsCatalogSources(data), nil
}
