package connectmac

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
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
				sources, err = a.MemberStore.AddAWSProfileSource(request.macCatalogSource)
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
	if replacement != nil && *replacement == original && slices.Contains(awsCatalogSources(data), original) {
		return awsCatalogSources(data), nil
	}
	for _, record := range data.Profiles {
		profile, err := ParseSingleProfileYAML(record.ProfileYAML)
		if err == nil && strings.TrimSpace(profile.AWS.Profile) == original.Profile &&
			strings.TrimSpace(profile.AWS.Region) == original.Region {
			return nil, errAWSProfileSourceInUse
		}
	}
	index := slices.Index(data.AWSProfiles, original)
	if index < 0 {
		return nil, errAWSProfileSourceMissing
	}
	if replacement == nil {
		data.AWSProfiles = slices.Delete(data.AWSProfiles, index, index+1)
	} else {
		if slices.Contains(awsCatalogSources(data), *replacement) {
			return nil, errAWSProfileSourceExists
		}
		data.AWSProfiles[index] = *replacement
	}
	if err := store.Save(data); err != nil {
		return nil, err
	}
	return awsCatalogSources(data), nil
}
