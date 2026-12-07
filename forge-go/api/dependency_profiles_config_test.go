package api

import (
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"

	"github.com/stretchr/testify/require"
)

const (
	vectorsType = "t.Vectors"
	chatType    = "t.Chat"
)

// fixtureProfileSource is an organization's profiles of the test
// implementations, one per preset, each its key's org default.
func fixtureProfileSource(t *testing.T) profileSource {
	t.Helper()
	db := newFixtureStore(t)
	deptest.Presets(t, db, filepath.Join("testdata", "implementations"), testOrgID)
	return newProfileSource(db, testOrgID)
}

func TestProfilesAreListedOnlyForTheirType(t *testing.T) {
	t.Setenv("EXAMPLE_API_KEY", "")
	source := fixtureProfileSource(t)
	vectors, err := safeConfiguredDependencyEntries(source, vectorsType, "", false)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"vectors", "vectors_local"}, dependencyEntryKeys(vectors),
		"a profile whose secret isn't set is listed too: credential readiness doesn't hide profiles")

	chat, err := safeConfiguredDependencyEntries(source, chatType, "", true)
	require.NoError(t, err)
	require.Equal(t, []string{"chat"}, dependencyEntryKeys(chat))
}

func dependencyEntryKeys(entries []ConfiguredDependencyEntry) []string {
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.Key)
	}
	return keys
}
