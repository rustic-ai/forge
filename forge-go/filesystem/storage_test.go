package filesystem

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/memblob"
)

func TestLocalFileStore(t *testing.T) {
	basePath := t.TempDir()
	resolver := NewFileSystemResolver(basePath)
	store := NewLocalFileStore(resolver)

	// Context for path
	orgID := "org-1"
	guildID := "guild-abcd"
	cfg := DependencyConfig{
		PathBase:       basePath,
		Protocol:       "file",
		StorageOptions: map[string]any{"auto_mkdir": true},
	}

	resolvedPath := resolver.ResolvePath(orgID, guildID, "")
	expectedPath := filepath.Join(basePath, orgID, guildID, GuildGlobalScope)
	assert.Equal(t, expectedPath, resolvedPath)

	// 1. Upload Test
	content := []byte("hello world")
	err := store.Upload(context.Background(), cfg, orgID, guildID, "", "test.txt", bytes.NewReader(content), int64(len(content)), "text/plain", map[string]any{"category": "test"})
	require.NoError(t, err)

	// 2. List Test
	files, err := store.List(context.Background(), cfg, orgID, guildID, "")
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "test.txt", files[0].Filename)
	assert.Equal(t, "text/plain", files[0].MimeType)
	assert.Equal(t, "test", files[0].Metadata["category"])

	// 3. Download Test
	downloadedContent, err := store.Read(context.Background(), cfg, orgID, guildID, "", "test.txt")
	require.NoError(t, err)
	assert.Equal(t, content, downloadedContent)

	// 4. Sanity Test - Directory Traversal Prevention
	err = store.Upload(context.Background(), cfg, orgID, guildID, "", "../evil.txt", bytes.NewReader(content), int64(len(content)), "text/plain", map[string]any{})
	assert.ErrorContains(t, err, "invalid filename")

	// 5. Delete Test
	err = store.Delete(context.Background(), cfg, orgID, guildID, "", "test.txt")
	require.NoError(t, err)

	filesAfter, _ := store.List(context.Background(), cfg, orgID, guildID, "")
	assert.Len(t, filesAfter, 0)
}

func TestDeleteGuildPrefixKeepsSiblingGuild(t *testing.T) {
	basePath := t.TempDir()
	store := NewLocalFileStore(NewFileSystemResolver(basePath))
	cfg := DependencyConfig{PathBase: basePath, Protocol: "file"}
	ctx := context.Background()
	for _, guildID := range []string{"guild-a", "guild-a2"} {
		require.NoError(t, store.Upload(ctx, cfg, "org-1", guildID, "agent-1", "file.txt", bytes.NewBufferString(guildID), int64(len(guildID)), "text/plain", nil))
		require.NoError(t, store.Upload(ctx, cfg, "org-1", guildID, "", "global.txt", bytes.NewBufferString(guildID), int64(len(guildID)), "text/plain", nil))
	}
	require.NoError(t, store.DeleteGuildPrefix(ctx, cfg, "org-1", "guild-a"))
	_, err := os.Stat(filepath.Join(basePath, "org-1", "guild-a"))
	require.ErrorIs(t, err, os.ErrNotExist)
	deleted, err := store.List(ctx, cfg, "org-1", "guild-a", "agent-1")
	require.NoError(t, err)
	require.Empty(t, deleted)
	sibling, err := store.List(ctx, cfg, "org-1", "guild-a2", "agent-1")
	require.NoError(t, err)
	require.Len(t, sibling, 1)
}

func TestUploadRejectsConcurrentDuplicateWithoutReplacingContent(t *testing.T) {
	root := t.TempDir()
	store := NewLocalFileStore(NewFileSystemResolver(root))
	otherStore := NewLocalFileStore(NewFileSystemResolver(root))
	cfg := DependencyConfig{PathBase: root, Protocol: "file"}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	for i, content := range []string{"first", "other"} {
		wg.Add(1)
		go func(index int, value string) {
			defer wg.Done()
			<-start
			writer := store
			if index == 1 {
				writer = otherStore
			}
			errs[index] = writer.Upload(context.Background(), cfg, "org", "guild", "", "shared.txt", bytes.NewBufferString(value), int64(len(value)), "text/plain", nil)
		}(i, content)
	}
	close(start)
	wg.Wait()
	winners := 0
	for _, err := range errs {
		if err == nil {
			winners++
		} else {
			require.ErrorIs(t, err, ErrFileAlreadyExists)
		}
	}
	require.Equal(t, 1, winners)
	content, err := store.Read(context.Background(), cfg, "org", "guild", "", "shared.txt")
	require.NoError(t, err)
	if errs[0] == nil {
		require.Equal(t, "first", string(content))
	} else {
		require.Equal(t, "other", string(content))
	}
	localUploadLocks.Lock()
	require.Empty(t, localUploadLocks.byKey)
	localUploadLocks.Unlock()
}

func TestCanceledLocalUploadWaitReleasesLockEntry(t *testing.T) {
	root := t.TempDir()
	store := NewLocalFileStore(NewFileSystemResolver(root))
	scope, err := store.Resolver().ResolveScope(DependencyConfig{PathBase: root, Protocol: "file"}, "org", "guild", "")
	require.NoError(t, err)
	release, err := acquireLocalUpload(context.Background(), scope, "waiting.txt")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = acquireLocalUpload(ctx, scope, "waiting.txt")
	require.ErrorIs(t, err, context.Canceled)
	release()
	localUploadLocks.Lock()
	require.Empty(t, localUploadLocks.byKey)
	localUploadLocks.Unlock()
}

func TestUploadAbortsOnLengthMismatchAndMetadataFailure(t *testing.T) {
	root := t.TempDir()
	store := NewLocalFileStore(NewFileSystemResolver(root))
	cfg := DependencyConfig{PathBase: root, Protocol: "file"}
	ctx := context.Background()
	err := store.Upload(ctx, cfg, "org", "guild", "", "short.txt", bytes.NewBufferString("123"), 4, "text/plain", nil)
	require.Error(t, err)
	exists, err := store.Exists(ctx, cfg, "org", "guild", "", "short.txt")
	require.NoError(t, err)
	require.False(t, exists)

	metaPath := filepath.Join(store.Resolver().ResolvePath("org", "guild", ""), ".failed.txt.meta")
	require.NoError(t, os.MkdirAll(metaPath, 0755))
	err = store.Upload(ctx, cfg, "org", "guild", "", "failed.txt", bytes.NewBufferString("123"), 3, "text/plain", nil)
	require.Error(t, err)
	exists, err = store.Exists(ctx, cfg, "org", "guild", "", "failed.txt")
	require.NoError(t, err)
	require.False(t, exists)
}

type interruptedUploadReader struct{ sent bool }

func (r *interruptedUploadReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errors.New("input disconnected")
}

func TestUploadAbortsOnReaderFailure(t *testing.T) {
	root := t.TempDir()
	store := NewLocalFileStore(NewFileSystemResolver(root))
	cfg := DependencyConfig{PathBase: root, Protocol: "file"}
	err := store.Upload(context.Background(), cfg, "org", "guild", "", "disconnected.txt", &interruptedUploadReader{}, 7, "text/plain", nil)
	require.ErrorContains(t, err, "input disconnected")
	exists, err := store.Exists(context.Background(), cfg, "org", "guild", "", "disconnected.txt")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestUploadStreamAcrossObjectStoreScopes(t *testing.T) {
	for _, protocol := range []string{"s3", "gcs"} {
		t.Run(protocol, func(t *testing.T) {
			store := NewLocalFileStore(NewFileSystemResolver(""))
			cfg := DependencyConfig{PathBase: protocol + "://test-bucket/prefix", Protocol: protocol}
			scope, err := store.Resolver().ResolveScope(cfg, "org", "guild", "")
			require.NoError(t, err)
			bucket := memblob.OpenBucket(nil)
			t.Cleanup(func() { _ = bucket.Close() })
			store.buckets[scope.BucketURL] = bucket

			ctx := context.Background()
			require.NoError(t, store.Upload(ctx, cfg, "org", "guild", "", "data.csv", bytes.NewBufferString("a,b\n1,2"), 7, "text/csv", nil))
			content, err := store.Read(ctx, cfg, "org", "guild", "", "data.csv")
			require.NoError(t, err)
			require.Equal(t, "a,b\n1,2", string(content))
			files, err := store.List(ctx, cfg, "org", "guild", "")
			require.NoError(t, err)
			require.Len(t, files, 1)
			require.Equal(t, float64(7), files[0].Metadata["content_length"])
			require.ErrorIs(t, store.Upload(ctx, cfg, "org", "guild", "", "data.csv", bytes.NewBufferString("other"), 5, "text/plain", nil), ErrFileAlreadyExists)
		})
	}
}
