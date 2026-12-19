package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
	"github.com/rustic-ai/forge/forge-go/appstore"
	"github.com/rustic-ai/forge/forge-go/forgepath"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/helper/idgen"
	"github.com/rustic-ai/forge/forge-go/version"
)

const (
	// DefaultStoresEnv lists app store URLs (comma separated) every
	// organization starts with. A default store someone removed stays
	// removed.
	DefaultStoresEnv = "FORGE_DEFAULT_STORES"
	// AppStoreRefreshEnv is how often stores are refreshed, as a Go duration
	// ("6h"); 0 refreshes only on request.
	AppStoreRefreshEnv = "FORGE_APP_STORE_REFRESH"

	defaultAppStoreRefresh = 6 * time.Hour
	downloadCacheTTL       = 10 * time.Minute
	downloadCacheEntries   = 4
	iconCacheTTL           = 24 * time.Hour
)

// AppStoreInfo is an app store an organization added.
type AppStoreInfo struct {
	ID          string     `json:"id"`
	URL         string     `json:"url"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Homepage    string     `json:"homepage,omitempty"`
	Default     bool       `json:"default"`
	AddedBy     string     `json:"added_by,omitempty"`
	AddedAt     time.Time  `json:"added_at"`
	FetchedAt   *time.Time `json:"fetched_at,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	AppCount    int        `json:"app_count"`
	// Warnings are the catalog entries Forge skipped.
	Warnings []string `json:"warnings"`
}

// AppStoreRef names the store an app came from.
type AppStoreRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// StoreAppVersion is one version of an app in a store.
type StoreAppVersion struct {
	Version    string     `json:"version"`
	Size       int64      `json:"size"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	// UpdatedAt is when the version was packed.
	UpdatedAt    *time.Time                `json:"updated_at,omitempty"`
	ReleaseNotes string                    `json:"release_notes,omitempty"`
	Requires     *appstore.CatalogRequires `json:"requires,omitempty"`
	SignedBy     []appstore.CatalogSigner  `json:"signed_by"`
	Yanked       *string                   `json:"yanked,omitempty"`
	// Compatible is false when the version needs another Forge.
	Compatible bool `json:"compatible"`
}

// StoreAppListing is one store's entry for an app.
type StoreAppListing struct {
	Store     AppStoreRef `json:"store"`
	Publisher string      `json:"publisher,omitempty"`
	// Page is the app's page on the store's website.
	Page string `json:"page,omitempty"`
	// Created is the day the app was first made (2026-03-10); UpdatedAt is
	// when the store's newest version was packed.
	Created   string            `json:"created,omitempty"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
	Versions  []StoreAppVersion `json:"versions"`
	// Newest is the newest version this Forge can install, if any.
	Newest string `json:"newest,omitempty"`
}

// StoreApp is an app offered by one or more of an organization's stores.
type StoreApp struct {
	AppID string `json:"app_id"`
	// Listing comes from the store with the newest version. Icon is a Forge
	// URL that proxies the store's icon.
	Listing appstore.CatalogListing `json:"listing"`
	// Created and UpdatedAt come from the same store as Listing.
	Created   string            `json:"created,omitempty"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
	Stores    []StoreAppListing `json:"stores"`
	// Newest is the newest installable version across stores and the store
	// that offers it.
	Newest      string `json:"newest,omitempty"`
	NewestStore string `json:"newest_store,omitempty"`
	// InstalledVersion is the organization's highest installed version.
	InstalledVersion string `json:"installed_version,omitempty"`
	UpdateAvailable  bool   `json:"update_available"`
	// InstalledYanked is why the installed version was withdrawn, if it was.
	InstalledYanked *string `json:"installed_yanked,omitempty"`
}

type addAppStoreRequest struct {
	URL            string `json:"url"`
	UserID         string `json:"user_id"`
	OrganizationID string `json:"organization_id"`
}

type storeInstallRequest struct {
	UserID         string `json:"user_id"`
	OrganizationID string `json:"organization_id"`
	// ApproveAccess approves the agent access an upgrade asks for beyond
	// what was approved for the installed version.
	ApproveAccess bool `json:"approve_access,omitempty"`
}

// appStoreService holds what store routes share: the fetch client and
// recent downloads, so installing right after inspecting doesn't download
// the package again.
type appStoreService struct {
	client  *appstore.Client
	refresh time.Duration

	mu        sync.Mutex
	downloads map[string]cachedDownload
	defaults  []string
}

type cachedDownload struct {
	data    []byte
	expires time.Time
}

var appStoreServiceMu sync.Mutex

func (s *Server) appStores() *appStoreService {
	appStoreServiceMu.Lock()
	defer appStoreServiceMu.Unlock()
	if s.appStoreService == nil {
		s.appStoreService = newAppStoreService()
	}
	return s.appStoreService
}

func newAppStoreService() *appStoreService {
	svc := &appStoreService{client: appstore.NewClient(), refresh: defaultAppStoreRefresh, downloads: map[string]cachedDownload{}}
	if raw := strings.TrimSpace(os.Getenv(AppStoreRefreshEnv)); raw != "" {
		if raw == "0" {
			svc.refresh = 0
		} else if every, err := time.ParseDuration(raw); err == nil && every > 0 {
			svc.refresh = every
		} else {
			slog.Warn("ignoring an invalid app store refresh interval", "env", AppStoreRefreshEnv, "value", raw)
		}
	}
	for _, raw := range strings.Split(os.Getenv(DefaultStoresEnv), ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		normalized, err := appstore.NormalizeStoreURL(raw)
		if err != nil {
			slog.Warn("ignoring an invalid default app store", "env", DefaultStoresEnv, "value", raw, "error", err)
			continue
		}
		svc.defaults = append(svc.defaults, normalized)
	}
	return svc
}

// download fetches a package version, from the cache when it was fetched in
// the last few minutes.
func (svc *appStoreService) download(ctx context.Context, entry appstore.CatalogVersion) ([]byte, error) {
	now := time.Now()
	svc.mu.Lock()
	for key, cached := range svc.downloads {
		if now.After(cached.expires) {
			delete(svc.downloads, key)
		}
	}
	if cached, ok := svc.downloads[entry.SHA256]; ok {
		svc.mu.Unlock()
		return cached.data, nil
	}
	svc.mu.Unlock()

	data, err := svc.client.Download(ctx, entry.URL, entry.Size, entry.SHA256)
	if err != nil {
		return nil, err
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.downloads) >= downloadCacheEntries {
		var oldest string
		for key, cached := range svc.downloads {
			if oldest == "" || cached.expires.Before(svc.downloads[oldest].expires) {
				oldest = key
			}
		}
		delete(svc.downloads, oldest)
	}
	svc.downloads[entry.SHA256] = cachedDownload{data: data, expires: now.Add(downloadCacheTTL)}
	return data, nil
}

// fetch fetches a store's catalog and saves the outcome. It returns the
// fetch error, if any; the store keeps its last good catalog.
func (s *Server) fetchAppStore(ctx context.Context, source store.AppStoreSource) error {
	// A removed store's ETag is cleared with its catalog, so a 304 always
	// refers to a catalog Forge still has.
	etag := source.ETag
	result := store.AppStoreFetch{CheckedAt: time.Now().UTC()}
	resp, err := s.appStores().client.FetchCatalog(ctx, source.URL, etag)
	if err == nil && !resp.NotModified {
		var catalog *appstore.Catalog
		catalog, _, err = appstore.Parse(resp.Data)
		if err == nil {
			result.Name, result.ETag, result.Catalog = catalog.Name, resp.ETag, store.RawJSON(resp.Data)
		}
	}
	if err == nil && resp.NotModified {
		result.NotModified = true
	}
	if err != nil {
		result.Error = err.Error()
	}
	if saveErr := s.store.SaveAppStoreFetch(source.ID, result); saveErr != nil && !errors.Is(saveErr, store.ErrNotFound) {
		return saveErr
	}
	return err
}

// parsedStore is a store and its last good catalog, with URLs resolved.
type parsedStore struct {
	source   store.AppStoreSource
	catalog  *appstore.Catalog
	warnings []string
}

func parseStore(source store.AppStoreSource) parsedStore {
	parsed := parsedStore{source: source, warnings: []string{}}
	// A store that was never fetched has no catalog, which the database
	// may hold as JSON null.
	if raw := bytes.TrimSpace(source.Catalog); len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return parsed
	}
	catalog, warnings, err := appstore.Parse(source.Catalog)
	if err != nil {
		parsed.warnings = append(parsed.warnings, err.Error())
		return parsed
	}
	if base, err := url.Parse(source.URL); err == nil {
		catalog.Resolve(base)
	}
	parsed.catalog = catalog
	parsed.warnings = append(parsed.warnings, warnings...)
	return parsed
}

func (p parsedStore) info() AppStoreInfo {
	info := AppStoreInfo{
		ID: p.source.ID, URL: p.source.URL, Name: p.source.Name, Default: p.source.Default,
		AddedBy: p.source.AddedBy, AddedAt: p.source.AddedAt, FetchedAt: p.source.FetchedAt,
		CheckedAt: p.source.CheckedAt, LastError: p.source.LastError, Warnings: p.warnings,
	}
	if p.catalog != nil {
		info.Description, info.Homepage, info.AppCount = p.catalog.Description, p.catalog.Homepage, len(p.catalog.Apps)
	}
	if info.Name == "" {
		info.Name = storeHost(p.source.URL)
	}
	return info
}

func (p parsedStore) ref() AppStoreRef {
	return AppStoreRef{ID: p.source.ID, Name: p.info().Name, URL: p.source.URL}
}

func storeHost(raw string) string {
	if parsed, err := url.Parse(raw); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return raw
}

// firstFetchWait is how long the request that adds an organization's
// default stores waits for their first fetch. Without it the first listing
// is empty: Studio's first run shows "no apps" and never asks again.
const firstFetchWait = 10 * time.Second

// ensureDefaultStores adds the default stores an organization has no row
// for (removed rows count) and fetches them, waiting up to firstFetchWait
// for those it added; a slower fetch finishes in the background.
func (s *Server) ensureDefaultStores(orgID string) {
	defaults := s.appStores().defaults
	if len(defaults) == 0 {
		return
	}
	rows, err := s.store.ListAppStoreSources(orgID, true)
	if err != nil {
		slog.Warn("list app stores", "org", orgID, "error", err)
		return
	}
	have := map[string]bool{}
	for _, row := range rows {
		have[row.URL] = true
	}
	var fetches sync.WaitGroup
	defer func() {
		done := make(chan struct{})
		go func() { fetches.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(firstFetchWait):
		}
	}()
	for _, storeURL := range defaults {
		if have[storeURL] {
			continue
		}
		source := store.AppStoreSource{ID: idgen.NewShortUUID(), OrgID: orgID, URL: storeURL, Default: true, AddedBy: "forge"}
		if err := s.store.CreateAppStoreSource(&source); err != nil {
			if !errors.Is(err, store.ErrConflict) {
				slog.Warn("add default app store", "url", storeURL, "error", err)
			}
			continue
		}
		fetches.Add(1)
		go func(source store.AppStoreSource) {
			defer fetches.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := s.fetchAppStore(ctx, source); err != nil {
				slog.Warn("fetch default app store", "url", source.URL, "error", err)
			}
		}(source)
	}
}

// orgStores lists an organization's stores with their catalogs.
func (s *Server) orgStores(orgID string) ([]parsedStore, error) {
	s.ensureDefaultStores(orgID)
	rows, err := s.store.ListAppStoreSources(orgID, false)
	if err != nil {
		return nil, err
	}
	stores := make([]parsedStore, 0, len(rows))
	for _, row := range rows {
		stores = append(stores, parseStore(row))
	}
	return stores, nil
}

// storeUserID is the user a store request is for: the caller, by the identity
// rule (identity.go). The query's user_id and the body's may name only the
// caller. It answers the request when it refuses.
func (s *Server) storeUserID(w http.ResponseWriter, r *http.Request, fromBody string) (string, bool) {
	named := strings.TrimSpace(r.URL.Query().Get("user_id"))
	if body := strings.TrimSpace(fromBody); named == "" {
		named = body
	} else if body != "" && body != named {
		ReplyError(w, http.StatusForbidden, "the request names another user")
		return "", false
	}
	userID, ok := s.requestUser(w, r, named)
	if !ok {
		return "", false
	}
	if userID == "" && s.localUI != nil {
		userID = s.localUI.user.ID
	}
	return userID, true
}

func decodeOptionalJSON(r *http.Request, out interface{}) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(out)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (s *Server) handleListAppStores() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		stores, err := s.orgStores(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]AppStoreInfo, 0, len(stores))
		for _, parsed := range stores {
			resp = append(resp, parsed.info())
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleAddAppStore() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req addAppStoreRequest
		if err := decodeOptionalJSON(r, &req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json: "+err.Error())
			return
		}
		orgID, orgOK := s.requestOrg(w, r, req.OrganizationID)
		if !orgOK {
			return
		}
		storeURL, err := appstore.NormalizeStoreURL(req.URL)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		existing, err := s.store.GetAppStoreSourceByURL(orgID, storeURL)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if existing != nil && existing.RemovedAt == nil {
			ReplyJSON(w, http.StatusConflict, map[string]string{"detail": "this store is already added", "id": existing.ID})
			return
		}

		// Check the store answers with a catalog before saving it.
		resp, err := s.appStores().client.FetchCatalog(r.Context(), storeURL, "")
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("the store couldn't be reached: %v", err))
			return
		}
		catalog, _, err := appstore.Parse(resp.Data)
		if err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s doesn't serve an app store catalog: %v", storeURL, err))
			return
		}

		userID, userOK := s.storeUserID(w, r, req.UserID)
		if !userOK {
			return
		}
		var id string
		if existing != nil {
			id = existing.ID
			if err := s.store.RestoreAppStoreSource(id, userID); err != nil {
				ReplyError(w, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			source := store.AppStoreSource{ID: idgen.NewShortUUID(), OrgID: orgID, URL: storeURL, AddedBy: userID}
			if err := s.store.CreateAppStoreSource(&source); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, store.ErrConflict) {
					status = http.StatusConflict
				}
				ReplyError(w, status, err.Error())
				return
			}
			id = source.ID
		}
		fetch := store.AppStoreFetch{CheckedAt: time.Now().UTC(), Name: catalog.Name, ETag: resp.ETag, Catalog: store.RawJSON(resp.Data)}
		if err := s.store.SaveAppStoreFetch(id, fetch); err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		saved, err := s.store.GetAppStoreSource(orgID, id)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusCreated, parseStore(*saved).info())
	}
}

func (s *Server) handleRemoveAppStore() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		if err := s.store.RemoveAppStoreSource(orgID, r.PathValue("store_id")); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				ReplyError(w, http.StatusNotFound, "no such store")
				return
			}
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleRefreshAppStore() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		source, ok := s.requestStore(w, r, orgID)
		if !ok {
			return
		}
		if err := s.fetchAppStore(r.Context(), *source); err != nil {
			slog.Info("refresh app store", "url", source.URL, "error", err)
		}
		saved, err := s.store.GetAppStoreSource(orgID, source.ID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ReplyJSON(w, http.StatusOK, parseStore(*saved).info())
	}
}

// requestStore loads the path's store for orgID, answering the request
// itself when it can't.
func (s *Server) requestStore(w http.ResponseWriter, r *http.Request, orgID string) (*store.AppStoreSource, bool) {
	if orgID == "" {
		ReplyError(w, http.StatusUnprocessableEntity, "organization_id is required")
		return nil, false
	}
	source, err := s.store.GetAppStoreSource(orgID, r.PathValue("store_id"))
	if errors.Is(err, store.ErrNotFound) {
		ReplyError(w, http.StatusNotFound, "no such store")
		return nil, false
	}
	if err != nil {
		ReplyError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return source, true
}

func storeVersions(entry appstore.CatalogApp) []StoreAppVersion {
	versions := make([]StoreAppVersion, 0, len(entry.Versions))
	for _, v := range entry.Versions {
		compatible, err := app.EngineSatisfied(v.Engines[app.EngineForge], version.Version)
		signedBy := v.SignedBy
		if signedBy == nil {
			signedBy = []appstore.CatalogSigner{}
		}
		versions = append(versions, StoreAppVersion{
			Version: v.Version, Size: v.Size, ReleasedAt: v.ReleasedAt, UpdatedAt: v.UpdatedAt, ReleaseNotes: v.ReleaseNotes,
			Requires: v.Requires, SignedBy: signedBy, Yanked: v.Yanked, Compatible: err == nil && compatible,
		})
	}
	return versions
}

func storeIconPath(storeID, appID string) string {
	return "/catalog/app-stores/" + url.PathEscape(storeID) + "/apps/" + url.PathEscape(appID) + "/icon"
}

// orgInstalledVersions returns, per app id, the organization's installed
// versions and the store each came from.
func (s *Server) orgInstalledVersions(orgID string) (map[string][]orgAppVersion, error) {
	versions, err := listOrgAppVersions(s.store)
	if err != nil {
		return nil, err
	}
	out := map[string][]orgAppVersion{}
	for _, v := range versions {
		if v.OrgID == orgID || v.OrgID == "" {
			out[v.AppID] = append(out[v.AppID], v)
		}
	}
	return out, nil
}

// yankedReason finds why a version was withdrawn: from the store it was
// installed from when known, else from any store.
func yankedReason(stores []parsedStore, appID, appVersion, storeID string) *string {
	var found *string
	for _, parsed := range stores {
		if parsed.catalog == nil {
			continue
		}
		entry := parsed.catalog.App(appID)
		if entry == nil {
			continue
		}
		if v := entry.Version(appVersion); v != nil && v.Yanked != nil {
			if parsed.source.ID == storeID {
				return v.Yanked
			}
			if found == nil {
				found = v.Yanked
			}
		}
	}
	return found
}

func (s *Server) handleListStoreApps() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		stores, err := s.orgStores(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		installed, err := s.orgInstalledVersions(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		apps := map[string]*StoreApp{}
		var order []string
		for _, parsed := range stores {
			if parsed.catalog == nil {
				continue
			}
			for _, entry := range parsed.catalog.Apps {
				item, ok := apps[entry.ID]
				if !ok {
					item = &StoreApp{AppID: entry.ID, Stores: []StoreAppListing{}}
					apps[entry.ID] = item
					order = append(order, entry.ID)
				}
				listing := StoreAppListing{Store: parsed.ref(), Publisher: entry.Publisher, Page: entry.Page,
					Created: entry.Created, UpdatedAt: entry.UpdatedAt, Versions: storeVersions(entry)}
				newest := entry.Newest(version.Version)
				if newest != nil {
					listing.Newest = newest.Version
				}
				// The listing shown comes from the store with the newest
				// version (the first store when none is installable).
				if item.Listing.Name == "" || (newest != nil && (item.Newest == "" || app.CompareVersions(newest.Version, item.Newest) > 0)) {
					item.Listing = entry.Listing
					item.Created, item.UpdatedAt = entry.Created, entry.UpdatedAt
					if entry.Listing.Icon != "" {
						item.Listing.Icon = storeIconPath(parsed.source.ID, entry.ID)
					}
				}
				if newest != nil && (item.Newest == "" || app.CompareVersions(newest.Version, item.Newest) > 0) {
					item.Newest, item.NewestStore = newest.Version, parsed.source.ID
				}
				item.Stores = append(item.Stores, listing)
			}
		}
		resp := make([]StoreApp, 0, len(order))
		for _, id := range order {
			item := apps[id]
			var highest *orgAppVersion
			for i, v := range installed[id] {
				if highest == nil || app.CompareVersions(v.Version, highest.Version) > 0 {
					highest = &installed[id][i]
				}
			}
			if highest != nil {
				item.InstalledVersion = highest.Version
				item.UpdateAvailable = item.Newest != "" && app.CompareVersions(item.Newest, highest.Version) > 0
				item.InstalledYanked = yankedReason(stores, id, highest.Version, highest.Install.StoreID)
			}
			resp = append(resp, *item)
		}
		sort.SliceStable(resp, func(i, j int) bool {
			return strings.ToLower(resp[i].Listing.Name) < strings.ToLower(resp[j].Listing.Name)
		})
		ReplyJSON(w, http.StatusOK, resp)
	}
}

// StoreDependency is a dependency implementation version a store offers.
type StoreDependency struct {
	Store        AppStoreRef              `json:"store"`
	ID           string                   `json:"id"`
	Version      string                   `json:"version"`
	ProvidedType string                   `json:"provided_type"`
	DisplayName  string                   `json:"display_name,omitempty"`
	Description  string                   `json:"description,omitempty"`
	Publisher    string                   `json:"publisher,omitempty"`
	SignedBy     []appstore.CatalogSigner `json:"signed_by"`
	// Added is true when this version is already stored.
	Added bool `json:"added"`
}

func (s *Server) handleListStoreDependencies() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		stores, err := s.orgStores(orgID)
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := []StoreDependency{}
		for _, parsed := range stores {
			if parsed.catalog == nil {
				continue
			}
			for _, dep := range parsed.catalog.DependencyReleases() {
				// A version needing a newer Forge isn't listed (compatibility-policy.md).
				if !dep.ForgeAccepts(version.Version) {
					continue
				}
				signedBy := dep.SignedBy
				if signedBy == nil {
					signedBy = []appstore.CatalogSigner{}
				}
				_, err := s.store.GetOrgDependencyImplementation(orgID, dep.ID, dep.Version)
				resp = append(resp, StoreDependency{
					Store: parsed.ref(), ID: dep.ID, Version: dep.Version, ProvidedType: dep.ProvidedType,
					DisplayName: dep.DisplayName, Description: dep.Description, Publisher: dep.Publisher,
					SignedBy: signedBy, Added: err == nil,
				})
			}
		}
		sort.SliceStable(resp, func(i, j int) bool {
			if resp[i].ID != resp[j].ID {
				return resp[i].ID < resp[j].ID
			}
			return app.CompareVersions(resp[i].Version, resp[j].Version) > 0
		})
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func iconCacheDir() string {
	return forgepath.Resolve(filepath.Join("app-store-cache", "icons"))
}

func (s *Server) handleStoreAppIcon() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, orgOK := s.requestOrg(w, r, "")
		if !orgOK {
			return
		}
		source, ok := s.requestStore(w, r, orgID)
		if !ok {
			return
		}
		parsed := parseStore(*source)
		var entry *appstore.CatalogApp
		if parsed.catalog != nil {
			entry = parsed.catalog.App(r.PathValue("app_id"))
		}
		if entry == nil || entry.Listing.Icon == "" {
			ReplyError(w, http.StatusNotFound, "this app has no icon in the store")
			return
		}
		sum := sha256.Sum256([]byte(entry.Listing.Icon))
		key := filepath.Join(iconCacheDir(), hex.EncodeToString(sum[:]))
		data, contentType := readCachedIcon(key)
		if data == nil {
			var err error
			data, contentType, err = s.appStores().client.FetchImage(r.Context(), entry.Listing.Icon)
			if err != nil {
				ReplyError(w, http.StatusBadGateway, err.Error())
				return
			}
			writeCachedIcon(key, data, contentType)
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// An SVG opened on its own can't run script or load anything.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func readCachedIcon(key string) ([]byte, string) {
	info, err := os.Stat(key)
	if err != nil || time.Since(info.ModTime()) > iconCacheTTL {
		return nil, ""
	}
	data, err := os.ReadFile(key)
	if err != nil {
		return nil, ""
	}
	contentType, err := os.ReadFile(key + ".type")
	if err != nil || !strings.HasPrefix(string(contentType), "image/") {
		return nil, ""
	}
	return data, string(contentType)
}

func writeCachedIcon(key string, data []byte, contentType string) {
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		return
	}
	for path, content := range map[string][]byte{key + ".type": []byte(contentType), key: data} {
		tmp := path + ".tmp-" + randomSuffix()
		if err := os.WriteFile(tmp, content, 0o600); err != nil {
			_ = os.Remove(tmp)
			return
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return
		}
	}
}

// storePackage downloads the path's app version from its store and checks
// it is the app and version the catalog says.
func (s *Server) storePackage(w http.ResponseWriter, r *http.Request, orgID string) (*app.Package, *store.AppStoreSource, *appstore.CatalogVersion, bool) {
	source, ok := s.requestStore(w, r, orgID)
	if !ok {
		return nil, nil, nil, false
	}
	appID, appVersion := r.PathValue("app_id"), r.PathValue("version")
	parsed := parseStore(*source)
	var entry *appstore.CatalogVersion
	if parsed.catalog != nil {
		if listed := parsed.catalog.App(appID); listed != nil {
			entry = listed.Version(appVersion)
		}
	}
	if entry == nil {
		ReplyError(w, http.StatusNotFound, fmt.Sprintf("%s doesn't offer %s %s", parsed.info().Name, appID, appVersion))
		return nil, nil, nil, false
	}
	data, err := s.appStores().download(r.Context(), *entry)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, appstore.ErrDigestMismatch) || errors.Is(err, app.ErrPackageTooLarge) {
			status = http.StatusUnprocessableEntity
		}
		ReplyError(w, status, fmt.Sprintf("downloading %s %s: %v", appID, appVersion, err))
		return nil, nil, nil, false
	}
	pkg, err := app.Read(data)
	if err != nil {
		ReplyError(w, http.StatusUnprocessableEntity, err.Error())
		return nil, nil, nil, false
	}
	if pkg.Manifest.ID != appID || pkg.Manifest.Version != appVersion {
		ReplyError(w, http.StatusUnprocessableEntity, fmt.Sprintf("the store lists %s %s, but the package is %s %s", appID, appVersion, pkg.Manifest.ID, pkg.Manifest.Version))
		return nil, nil, nil, false
	}
	return pkg, source, entry, true
}

func yankedMessage(reason string) string {
	return fmt.Sprintf("The store withdrew this version: %s", reason)
}

func (s *Server) handleInspectStoreApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req storeInstallRequest
		if err := decodeOptionalJSON(r, &req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json: "+err.Error())
			return
		}
		orgID, orgOK := s.requestOrg(w, r, req.OrganizationID)
		if !orgOK {
			return
		}
		userID, userOK := s.storeUserID(w, r, req.UserID)
		if !userOK {
			return
		}
		pkg, _, entry, ok := s.storePackage(w, r, orgID)
		if !ok {
			return
		}
		resp, err := s.inspectPackage(r.Context(), pkg, orgID, appSourceStore, false, effectInstaller{userID: userID, orgAdmin: s.holdsOrgPermission(r, PermissionOrgEffectsManage)})
		if err != nil {
			ReplyError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if entry.Yanked != nil {
			resp.Errors = append(resp.Errors, yankedMessage(*entry.Yanked))
			resp.Installable = false
		}
		ReplyJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) handleInstallStoreApp() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req storeInstallRequest
		if err := decodeOptionalJSON(r, &req); err != nil {
			ReplyError(w, http.StatusUnprocessableEntity, "invalid json: "+err.Error())
			return
		}
		orgID, orgOK := s.requestOrg(w, r, req.OrganizationID)
		if !orgOK {
			return
		}
		userID, userOK := s.storeUserID(w, r, req.UserID)
		if !userOK {
			return
		}
		if !s.orgPermission(w, r, PermissionOrgServicesShare, installPermissionDetail) {
			return
		}
		pkg, source, entry, ok := s.storePackage(w, r, orgID)
		if !ok {
			return
		}
		if entry.Yanked != nil {
			ReplyError(w, http.StatusUnprocessableEntity, yankedMessage(*entry.Yanked))
			return
		}
		status, body := s.installPackage(r.Context(), pkg, installRequest{
			userID: userID, orgID: orgID, source: appSourceStore, approveAccess: req.ApproveAccess, orgAdmin: s.holdsOrgPermission(r, PermissionOrgEffectsManage),
			mayShare: s.holdsOrgPermission(r, PermissionOrgServicesShare),
			origin:   &storeOrigin{StoreID: source.ID, StoreURL: source.URL, SHA256: entry.SHA256},
		})
		ReplyJSON(w, status, body)
	}
}

func (s *Server) registerAppStoreRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /catalog/app-stores", s.handleListAppStores())
	mux.HandleFunc("POST /catalog/app-stores", sameSiteOnly(s.handleAddAppStore()))
	mux.HandleFunc("GET /catalog/app-stores/apps", s.handleListStoreApps())
	mux.HandleFunc("GET /catalog/app-stores/dependencies", s.handleListStoreDependencies())
	mux.HandleFunc("DELETE /catalog/app-stores/{store_id}", sameSiteOnly(s.handleRemoveAppStore()))
	mux.HandleFunc("POST /catalog/app-stores/{store_id}/refresh", sameSiteOnly(s.handleRefreshAppStore()))
	mux.HandleFunc("GET /catalog/app-stores/{store_id}/apps/{app_id}/icon", s.handleStoreAppIcon())
	mux.HandleFunc("POST /catalog/app-stores/{store_id}/apps/{app_id}/{version}/inspect", sameSiteOnly(s.handleInspectStoreApp()))
	mux.HandleFunc("POST /catalog/app-stores/{store_id}/apps/{app_id}/{version}/install", sameSiteOnly(s.handleInstallStoreApp()))
}

// StartAppStoreRefresh refreshes stores in the background on the
// FORGE_APP_STORE_REFRESH interval.
func (s *Server) StartAppStoreRefresh(ctx context.Context) {
	every := s.appStores().refresh
	if every <= 0 {
		return
	}
	tick := time.Minute
	if every < tick {
		tick = every
	}
	go func() {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			s.refreshDueAppStores(ctx, every)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// refreshDueAppStores fetches the stores last checked more than every ago.
// A lease stops two servers sharing a database from fetching the same store.
func (s *Server) refreshDueAppStores(ctx context.Context, every time.Duration) {
	due, err := s.store.ListDueAppStoreSources(time.Now().Add(-every))
	if err != nil {
		slog.Warn("list app stores to refresh", "error", err)
		return
	}
	owner := s.owner()
	for _, source := range due {
		if ctx.Err() != nil {
			return
		}
		if err := s.store.ClaimAppStoreSource(source.ID, owner, time.Now().Add(2*time.Minute)); err != nil {
			continue
		}
		fetchCtx, cancel := context.WithTimeout(ctx, time.Minute)
		if err := s.fetchAppStore(fetchCtx, source); err != nil {
			slog.Info("refresh app store", "url", source.URL, "error", err)
		}
		cancel()
		_ = s.store.ReleaseAppStoreSource(source.ID, owner)
	}
}

// applyStoreInfo adds the store an install came from, whether a store
// withdrew its version, and (on the latest row) the newest version the
// organization's stores offer.
func applyStoreInfo(item *AppInstallResponse, install store.AppInstall, stores []parsedStore) {
	if install.StoreID != "" {
		item.Store = &AppStoreRef{ID: install.StoreID, URL: install.StoreURL, Name: storeHost(install.StoreURL)}
		for _, parsed := range stores {
			if parsed.source.ID == install.StoreID {
				ref := parsed.ref()
				item.Store = &ref
			}
		}
	}
	item.Yanked = yankedReason(stores, install.AppID, install.Version, install.StoreID)
	if !item.Latest {
		return
	}
	for _, parsed := range stores {
		if parsed.catalog == nil {
			continue
		}
		entry := parsed.catalog.App(install.AppID)
		if entry == nil {
			continue
		}
		if newest := entry.Newest(version.Version); newest != nil && app.CompareVersions(newest.Version, install.Version) > 0 &&
			(item.AvailableVersion == "" || app.CompareVersions(newest.Version, item.AvailableVersion) > 0) {
			item.AvailableVersion = newest.Version
		}
	}
}
