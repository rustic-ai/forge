package oauth

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderVisibilityAndSignIn(t *testing.T) {
	m := NewManager(&ProvidersConfig{Providers: map[string]ProviderConfig{
		"global":  {DisplayName: "Global"},
		"person":  {DisplayName: "Person", SignIn: SignInPerson},
		"orgonly": {Visibility: VisibilityOrganization, Organizations: []string{"org-a"}},
		"private": {Visibility: VisibilityPrivate, Owner: "u1"},
	}})
	ids := func(org, user string) []string {
		out := []string{}
		for _, p := range m.ConfiguredProviders(org, user) {
			out = append(out, p.ID)
		}
		return out
	}
	assert.Equal(t, []string{"global", "orgonly", "person", "private"}, ids("org-a", "u1"))
	assert.Equal(t, []string{"global", "person"}, ids("org-b", "u2"))

	subject, err := m.Subject("org-a", "u1", "global")
	require.NoError(t, err)
	assert.Equal(t, "org-a", subject)
	subject, err = m.Subject("org-a", "u1", "person")
	require.NoError(t, err)
	assert.Equal(t, PersonSubject("org-a", "u1"), subject)
	subject, err = m.Subject("org-a", "u1", "private")
	require.NoError(t, err)
	assert.Equal(t, PersonSubject("org-a", "u1"), subject)
	_, err = m.Subject("org-a", "", "person")
	assert.True(t, errors.Is(err, ErrPersonRequired))
	assert.EqualError(t, err, "Person needs the sign-in of the person launching, and no one started this launch")

	// One person's token is never another's, nor the organization's.
	m.SeedToken(PersonSubject("org-a", "u1"), "person", "t1")
	connected, err := m.IsConnected(PersonSubject("org-a", "u2"), "person")
	require.NoError(t, err)
	assert.False(t, connected)
	connected, err = m.IsConnected("org-a", "person")
	require.NoError(t, err)
	assert.False(t, connected)
	token, err := m.GetAccessToken(t.Context(), PersonSubject("org-a", "u1"), "person")
	require.NoError(t, err)
	assert.Equal(t, "t1", token)
	orgID, providerID, ok := ParseOAuthKey(StoreKey(PersonSubject("org-a", "u1"), "person"))
	require.True(t, ok)
	assert.Equal(t, PersonSubject("org-a", "u1"), orgID)
	assert.Equal(t, "person", providerID)

	// ListProviders leaves out what the person can't see.
	for _, id := range []string{"global", "person", "orgonly", "private"} {
		require.NoError(t, m.ActivateProviderRequirements("", id, nil))
	}
	listed, err := m.ListProviders("org-b", "u2", "https://forge.example.com")
	require.NoError(t, err)
	names := []string{}
	for _, p := range listed {
		names = append(names, p.ID)
	}
	assert.ElementsMatch(t, []string{"global", "person"}, names)
}

func TestProviderFileRefusesBadVisibility(t *testing.T) {
	for name, body := range map[string]string{
		"private without owner":           "providers:\n  p:\n    visibility: private\n",
		"organization without orgs":       "providers:\n  p:\n    visibility: organization\n",
		"private with organization login": "providers:\n  p:\n    visibility: private\n    owner: u1\n    sign_in: organization\n",
		"unknown visibility":              "providers:\n  p:\n    visibility: everyone\n",
		"unknown sign-in":                 "providers:\n  p:\n    sign_in: team\n",
	} {
		path := filepath.Join(t.TempDir(), "oauth-providers.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		_, err := LoadProvidersConfig(path)
		assert.Error(t, err, name)
	}
	path := filepath.Join(t.TempDir(), "oauth-providers.yaml")
	require.NoError(t, os.WriteFile(path, []byte("providers:\n  p:\n    visibility: private\n    owner: u1\n"), 0o600))
	cfg, err := LoadProvidersConfig(path)
	require.NoError(t, err)
	assert.True(t, cfg.Providers["p"].PerPerson())
}
