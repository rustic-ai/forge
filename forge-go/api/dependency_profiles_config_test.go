package api

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/dependencies"
	"github.com/rustic-ai/forge/forge-go/dependencies/deptest"

	"github.com/stretchr/testify/require"
)

const (
	baseKVStoreType  = "rustic_ai.core.guild.agent_ext.depends.kvstore.base.BaseKVStore"
	fileSystemType   = "fsspec.implementations.dirfs.DirFileSystem"
	codeRunnerType   = "rustic_ai.core.guild.agent_ext.depends.code_execution.stateless.code_runner.CodeRunner"
	embeddingsType   = "rustic_ai.core.guild.agent_ext.depends.embeddings.embeddings.Embeddings"
	vectorStoreType  = "rustic_ai.core.guild.agent_ext.depends.vectorstore.vectorstore.VectorStore"
	textSplitterType = "rustic_ai.core.guild.agent_ext.depends.text_splitter.text_splitter.TextSplitter"
	kbBackendType    = "rustic_ai.core.knowledgebase.kbindex_backend.KBIndexBackend"
	llmType          = "rustic_ai.core.guild.agent_ext.depends.llm.llm.LLM"
)

func bundledImplementationsDir() string {
	return filepath.Join("..", "conf", "implementations")
}

func TestBundledImplementationsUseCanonicalTypes(t *testing.T) {
	impls, err := dependencies.LoadDir(bundledImplementationsDir())
	require.NoError(t, err)
	presets := map[string]*dependencies.Implementation{}
	for _, impl := range impls {
		for _, preset := range impl.Presets {
			presets[preset.ProfileID(impl.ID)] = impl
		}
	}

	expected := map[string]string{
		"kvstore":                baseKVStoreType,
		"filesystem":             fileSystemType,
		"code_runner":            codeRunnerType,
		"embeddings":             embeddingsType,
		"embeddings_local_nomic": embeddingsType,
		"vectorstore":            vectorStoreType,
		"textsplitter":           textSplitterType,
		"kb_backend":             kbBackendType,
	}
	for key, providedType := range expected {
		require.Contains(t, presets, key)
		require.Equal(t, providedType, presets[key].ProvidedType, "preset %q", key)
	}
	for key, impl := range presets {
		if key == "llm" || strings.HasPrefix(key, "llm_") {
			require.Equal(t, llmType, impl.ProvidedType, "chat preset %q", key)
		}
		if impl.Package != "" {
			require.Contains(t, impl.Package, "==", "implementation %s pins its package", impl.ID)
		}
	}
	require.Equal(t, "rustic_ai.langchain.agent_ext.embeddings.openai.OpenAIEmbeddingsResolver", presets["embeddings_local_nomic"].ClassName)
	require.NotContains(t, presets, "llm_local_nomic_embed")
}

func bundledProfileSource(t *testing.T) profileSource {
	t.Helper()
	db := newFixtureStore(t)
	deptest.Presets(t, db, bundledImplementationsDir(), testOrgID)
	return newProfileSource(db, testOrgID)
}

func TestNomicProfileIsReturnedOnlyForEmbeddings(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "must-not-affect-readiness")
	source := bundledProfileSource(t)
	embeddingProfiles, err := safeConfiguredDependencyEntries(source, embeddingsType, "", false)
	require.NoError(t, err)
	require.Contains(t, dependencyEntryKeys(embeddingProfiles), "embeddings_local_nomic")

	llmProfiles, err := safeConfiguredDependencyEntries(source, llmType, "", false)
	require.NoError(t, err)
	require.NotContains(t, dependencyEntryKeys(llmProfiles), "embeddings_local_nomic")

	allEmbeddingProfiles, err := safeConfiguredDependencyEntries(source, embeddingsType, "", true)
	require.NoError(t, err)
	require.Contains(t, dependencyEntryKeys(allEmbeddingProfiles), "embeddings")
	require.Contains(t, dependencyEntryKeys(embeddingProfiles), "embeddings", "credential readiness must not hide profiles")
}

func TestEveryCanonicalTypeCanBeQueried(t *testing.T) {
	source := bundledProfileSource(t)
	expected := map[string]string{
		baseKVStoreType:  "kvstore",
		fileSystemType:   "filesystem",
		codeRunnerType:   "code_runner",
		embeddingsType:   "embeddings_local_nomic",
		vectorStoreType:  "vectorstore",
		textSplitterType: "textsplitter",
		kbBackendType:    "kb_backend",
		llmType:          "llm",
	}
	for providedType, expectedKey := range expected {
		entries, err := safeConfiguredDependencyEntries(source, providedType, "", true)
		require.NoError(t, err, "provided_type %q", providedType)
		require.Contains(t, dependencyEntryKeys(entries), expectedKey, "provided_type %q", providedType)
	}
}

func dependencyEntryKeys(entries []ConfiguredDependencyEntry) []string {
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, entry.Key)
	}
	return keys
}
