package store

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOAuthProviderStore(t *testing.T) {
	db := newUpgradeTestStore(t)
	acme := func(org string) *OAuthProvider {
		return &OAuthProvider{OrgID: org, ID: "acme", Name: "Acme", URL: "https://idp.example.com", Scopes: JSONBStringList{"read"}, UsePKCE: true, CreatedBy: "admin"}
	}

	first := acme("org1")
	require.NoError(t, db.CreateOAuthProvider(first))
	assert.Equal(t, int64(1), first.Revision)
	require.ErrorIs(t, db.CreateOAuthProvider(acme("org1")), ErrConflict)
	// Another organization's id is its own.
	require.NoError(t, db.CreateOAuthProvider(acme("org2")))

	got, err := db.GetOAuthProvider("org1", "acme")
	require.NoError(t, err)
	assert.Equal(t, JSONBStringList{"read"}, got.Scopes)
	_, err = db.GetOAuthProvider("org3", "acme")
	require.ErrorIs(t, err, ErrNotFound)

	got.Name = "Acme Corp"
	require.NoError(t, db.UpdateOAuthProvider(got, func(*OAuthProvider) (bool, error) { return false, nil }))
	assert.Equal(t, int64(1), got.Revision)
	got.Scopes = JSONBStringList{"read", "write"}
	raise := func(*OAuthProvider) (bool, error) { return true, nil }
	require.NoError(t, db.UpdateOAuthProvider(got, raise))
	assert.Equal(t, int64(2), got.Revision)
	// decide sees the stored row and may cancel the edit.
	refused := errors.New("changed")
	err = db.UpdateOAuthProvider(got, func(current *OAuthProvider) (bool, error) {
		assert.Equal(t, int64(2), current.Revision)
		return false, refused
	})
	require.ErrorIs(t, err, refused)

	// A removed provider is gone, and its id starts a higher revision.
	require.NoError(t, db.RemoveOAuthProvider("org1", "acme"))
	_, err = db.GetOAuthProvider("org1", "acme")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, db.RemoveOAuthProvider("org1", "acme"), ErrNotFound)
	require.ErrorIs(t, db.UpdateOAuthProvider(got, raise), ErrNotFound)
	rows, err := db.ListOAuthProviders("org1")
	require.NoError(t, err)
	assert.Empty(t, rows)
	again := acme("org1")
	require.NoError(t, db.CreateOAuthProvider(again))
	assert.Equal(t, int64(3), again.Revision)

	rows, err = db.ListOAuthProviders("org2")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(1), rows[0].Revision)
}
