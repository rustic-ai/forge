package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAppStoreSourceLifecycle(t *testing.T) {
	db := newUpgradeTestStore(t)
	source := &AppStoreSource{ID: "s1", OrgID: "org", URL: "https://a.example/rustic-store.json", AddedBy: "u"}
	require.NoError(t, db.CreateAppStoreSource(source))
	require.ErrorIs(t, db.CreateAppStoreSource(&AppStoreSource{ID: "s2", OrgID: "org", URL: source.URL}), ErrConflict)
	require.NoError(t, db.CreateAppStoreSource(&AppStoreSource{ID: "s3", OrgID: "other", URL: source.URL}), "another org can add the same URL")

	// A good fetch saves the catalog; a failed one keeps it.
	checked := time.Now()
	require.NoError(t, db.SaveAppStoreFetch("s1", AppStoreFetch{CheckedAt: checked, Name: "A", ETag: `"1"`, Catalog: RawJSON(`{"schema":1}`)}))
	require.NoError(t, db.SaveAppStoreFetch("s1", AppStoreFetch{CheckedAt: checked.Add(time.Minute), Error: "boom"}))
	got, err := db.GetAppStoreSource("org", "s1")
	require.NoError(t, err)
	require.Equal(t, "A", got.Name)
	require.Equal(t, `"1"`, got.ETag)
	require.JSONEq(t, `{"schema":1}`, string(got.Catalog))
	require.Equal(t, "boom", got.LastError)
	require.WithinDuration(t, checked, *got.FetchedAt, time.Second)
	require.WithinDuration(t, checked.Add(time.Minute), *got.CheckedAt, time.Second)
	require.NoError(t, db.SaveAppStoreFetch("s1", AppStoreFetch{CheckedAt: checked.Add(2 * time.Minute), NotModified: true}))
	got, _ = db.GetAppStoreSource("org", "s1")
	require.Empty(t, got.LastError)
	require.Equal(t, "A", got.Name, "a 304 keeps the catalog")

	_, err = db.GetAppStoreSource("other", "s1")
	require.ErrorIs(t, err, ErrNotFound, "stores are per organization")

	// Removal keeps a tombstone that GetAppStoreSourceByURL still finds.
	require.NoError(t, db.RemoveAppStoreSource("org", "s1"))
	require.ErrorIs(t, db.RemoveAppStoreSource("org", "s1"), ErrNotFound)
	_, err = db.GetAppStoreSource("org", "s1")
	require.ErrorIs(t, err, ErrNotFound)
	listed, err := db.ListAppStoreSources("org", false)
	require.NoError(t, err)
	require.Empty(t, listed)
	listed, err = db.ListAppStoreSources("org", true)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	removed, err := db.GetAppStoreSourceByURL("org", source.URL)
	require.NoError(t, err)
	require.NotNil(t, removed.RemovedAt)
	require.Nil(t, removed.Catalog)
	require.ErrorIs(t, db.SaveAppStoreFetch("s1", AppStoreFetch{CheckedAt: time.Now(), Name: "late"}), ErrNotFound, "a removed store isn't refilled")

	require.NoError(t, db.RestoreAppStoreSource("s1", "v"))
	got, err = db.GetAppStoreSource("org", "s1")
	require.NoError(t, err)
	require.Equal(t, "v", got.AddedBy)
	require.Nil(t, got.CheckedAt)
}

func TestAppStoreSourceDueAndLease(t *testing.T) {
	db := newUpgradeTestStore(t)
	for _, id := range []string{"fresh", "stale", "never", "gone"} {
		require.NoError(t, db.CreateAppStoreSource(&AppStoreSource{ID: id, OrgID: "org", URL: "https://" + id + ".example/"}))
	}
	now := time.Now()
	require.NoError(t, db.SaveAppStoreFetch("fresh", AppStoreFetch{CheckedAt: now}))
	require.NoError(t, db.SaveAppStoreFetch("stale", AppStoreFetch{CheckedAt: now.Add(-7 * time.Hour)}))
	require.NoError(t, db.RemoveAppStoreSource("org", "gone"))

	due, err := db.ListDueAppStoreSources(now.Add(-6 * time.Hour))
	require.NoError(t, err)
	var ids []string
	for _, source := range due {
		ids = append(ids, source.ID)
	}
	require.ElementsMatch(t, []string{"stale", "never"}, ids)

	require.NoError(t, db.ClaimAppStoreSource("stale", "a", now.Add(time.Minute)))
	require.ErrorIs(t, db.ClaimAppStoreSource("stale", "b", now.Add(time.Minute)), ErrConflict)
	require.NoError(t, db.ReleaseAppStoreSource("stale", "a"))
	require.NoError(t, db.ClaimAppStoreSource("stale", "b", now.Add(time.Minute)))
	require.ErrorIs(t, db.ClaimAppStoreSource("gone", "a", now.Add(time.Minute)), ErrConflict, "removed stores aren't refreshed")
}
