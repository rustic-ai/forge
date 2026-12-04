package guild

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/require"
)

func TestMergeRequiredDependenciesUsesAppProfilesLast(t *testing.T) {
	appsDir := filepath.Join(t.TempDir(), "apps")
	t.Setenv("FORGE_APPS_DIR", appsDir)
	appDir := filepath.Join(appsDir, "com.example.search", "1.0.0")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "profiles.yaml"), []byte(`
search:
  class_name: app.SearchResolver
news:
  class_name: app.NewsResolver
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "installed.json"), []byte("{}"), 0o644))

	db, err := store.NewGormStore("sqlite", "file::memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const className = "test.SearchAgent"
	require.NoError(t, db.RegisterAgent(&store.CatalogAgentEntry{
		QualifiedClassName: className,
		AgentName:          "Search Agent",
		AgentDependencies: store.JSONB{
			"search": map[string]interface{}{"required_type": "test.Search"},
			"news":   map[string]interface{}{"required_type": "test.News"},
		},
	}))

	hostPath := filepath.Join(t.TempDir(), "deps.yaml")
	require.NoError(t, os.WriteFile(hostPath, []byte(`
search:
  class_name: host.SearchResolver
`), 0o644))
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "a", ClassName: className}}}

	paths := append([]string{hostPath}, appProfilePaths(nil)...)
	require.Len(t, paths, 2)
	require.NoError(t, mergeRequiredDependencies(spec, db, paths...))
	require.Equal(t, "host.SearchResolver", spec.DependencyMap["search"].ClassName)
	require.Equal(t, "app.NewsResolver", spec.DependencyMap["news"].ClassName)
}
