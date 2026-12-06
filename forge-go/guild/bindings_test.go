package guild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"
	"github.com/rustic-ai/forge/forge-go/guild/store"
	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/rustic-ai/forge/forge-go/registry"
	"github.com/stretchr/testify/require"
)

func useRegistry(t *testing.T, yaml string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.yaml")
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o644))
	previous := LoadRegistry
	LoadRegistry = func() (*registry.Registry, error) { return registry.Load(path, nil) }
	t.Cleanup(func() { LoadRegistry = previous })
}

const needsRegistry = `entries:
  - id: Writer
    class_name: rustic_ai.core.test.Writer
    runtime: uvx
    package: test-writer
    needs:
      - {key: filesystem, type: t.FS, scopes: [guild]}
      - {key: llm, type: t.LLM, scopes: [agent]}
  - id: Reader
    class_name: rustic_ai.core.test.Reader
    runtime: uvx
    package: test-reader
    needs:
      - {key: filesystem, type: t.FS, scopes: [agent]}
`

func TestBindDependenciesUsesAppThenOrgBindings(t *testing.T) {
	useRegistry(t, needsRegistry)
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "deps.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	deptest.Bound(t, db, "org", "filesystem", "t.FS", "fs.Resolver", map[string]interface{}{"path_base": "/data"})
	deptest.Bound(t, db, "org", "llm", "t.LLM", "org.LLMResolver", nil)
	deptest.Implementation(t, db, dependenciesImpl("test.dep.app-llm", "app.LLMResolver", "t.LLM", "app-llm==2.0.0"))
	deptest.Profile(t, db, "org", "app-llm", "test.dep.app-llm", nil, nil)
	deptest.AppBinding(t, db, "org", "com.example.app", "llm", "t.LLM", "app-llm")

	app := &protocol.AppRef{ID: "com.example.app", Version: "1.0.0"}
	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{
		{ID: "w", Name: "Writer", ClassName: "rustic_ai.core.test.Writer", ForgeApp: app},
		{ID: "r", Name: "Reader", ClassName: "rustic_ai.core.test.Reader", ForgeApp: app},
	}}
	profiles, err := bindDependencies(spec, db, "org", nil)
	require.NoError(t, err)
	require.Equal(t, "fs.Resolver", spec.DependencyMap["filesystem"].ClassName, "a shared key is bound once, in the guild map")
	require.Equal(t, "app.LLMResolver", spec.DependencyMap["llm"].ClassName)
	require.Equal(t, []string{"app-llm", "filesystem"}, profiles["w"])
	require.Equal(t, []string{"app-llm==2.0.0"}, spec.Agents[0].ForgeExtraDeps)
	require.Empty(t, spec.Agents[1].ForgeExtraDeps)
}

func TestBindDependenciesRefusesAnUnboundNeed(t *testing.T) {
	useRegistry(t, needsRegistry)
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "deps.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	deptest.Bound(t, db, "org", "filesystem", "t.FS", "fs.Resolver", nil)

	spec := &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "w", Name: "Writer", ClassName: "rustic_ai.core.test.Writer"}}}
	_, err = bindDependencies(spec, db, "org", nil)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "llm (t.LLM), needed by Writer"), err.Error())

	// An agent's spec can't bind a resolver of its own.
	spec.Agents[0].DependencyMap = map[string]protocol.DependencySpec{"llm": {ClassName: "own.Resolver"}}
	_, err = bindDependencies(spec, db, "org", nil)
	require.ErrorContains(t, err, `binds "llm" to own.Resolver itself`)

	// A binding Forge made earlier, the spec of one of the organization's
	// profiles, is kept.
	deptest.Bound(t, db, "org", "llm", "t.LLM", "org.LLMResolver", nil)
	spec = &protocol.GuildSpec{Agents: []protocol.AgentSpec{{ID: "w", Name: "Writer", ClassName: "rustic_ai.core.test.Writer"}}}
	_, err = bindDependencies(spec, db, "org", nil)
	require.NoError(t, err)
	spec.Agents[0].DependencyMap = map[string]protocol.DependencySpec{"llm": spec.DependencyMap["llm"]}
	spec.DependencyMap = nil
	_, err = bindDependencies(spec, db, "org", nil)
	require.NoError(t, err)
}

func dependenciesImpl(id, className, providedType, pkg string) dependencies.Implementation {
	return dependencies.Implementation{ID: id, ClassName: className, ProvidedType: providedType, Package: pkg}
}

func TestBindDependenciesRefusesAnUntypedPluginNeed(t *testing.T) {
	useRegistry(t, needsRegistry)
	db, err := store.NewGormStore(store.DriverSQLite, filepath.Join(t.TempDir(), "deps.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	deptest.Bound(t, db, "org", "filesystem", "t.FS", "fs.Resolver", nil)
	// An untyped org binding for the key gives no type: the need must have one.
	deptest.Bound(t, db, "org", "memory", "t.Memory", "memory.Resolver", nil)

	reader := func() *protocol.GuildSpec {
		return &protocol.GuildSpec{Agents: []protocol.AgentSpec{{
			ID: "r", Name: "Reader", ClassName: "rustic_ai.core.test.Reader", AdditionalDependencies: []string{"memory"},
		}}}
	}
	_, err = bindDependencies(reader(), db, "org", nil)
	require.ErrorContains(t, err, `agent "Reader" lists "memory" in additional_dependencies, but its app doesn't say what type it is`)

	// A profile chosen at launch gives the type.
	spec := reader()
	profile, err := dependencies.LoadProfile(db, "org", "memory")
	require.NoError(t, err)
	spec.Agents[0].DependencyMap = map[string]protocol.DependencySpec{"memory": profile.Spec()}
	_, err = bindDependencies(spec, db, "org", map[string][]string{"r": {"memory"}})
	require.NoError(t, err)

	// So does the guild's dependency_map, as a stored spec holds it.
	spec = reader()
	spec.DependencyMap = map[string]protocol.DependencySpec{"memory": profile.Spec()}
	_, err = bindDependencies(spec, db, "org", nil)
	require.NoError(t, err)
}
