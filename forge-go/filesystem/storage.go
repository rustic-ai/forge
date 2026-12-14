package filesystem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gocloud.dev/blob"
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/gcsblob"
	_ "gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"
	"google.golang.org/api/iterator"
)

type FileMeta struct {
	Filename      string         `json:"filename"`
	ContentType   string         `json:"content_type"`
	ContentLength int64          `json:"content_length"`
	UploadedAt    string         `json:"uploaded_at"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

const DefaultMaxFileUploadBytes int64 = 100 << 20

type LocalFileStore struct {
	resolver *FileSystemResolver
	mu       sync.Mutex
	buckets  map[string]*blob.Bucket
}

var (
	ErrFileAlreadyExists = errors.New("file already exists")
	ErrFileNotFound      = errors.New("file not found")
	localUploadLocks     = struct {
		sync.Mutex
		byKey map[string]*localUploadLock
	}{byKey: make(map[string]*localUploadLock)}
)

type localUploadLock struct {
	guard chan struct{}
	users int
}

// Serialize uploads of the same local object within this Forge process, so the
// Exists check and the write happen as one step. fileblob's IfNotExist check is
// only atomic within one process; remote object stores rely on their own
// conditional writes.
func acquireLocalUpload(ctx context.Context, scope Scope, key string) (func(), error) {
	lockKey := scope.BucketURL + "/" + key
	localUploadLocks.Lock()
	lock := localUploadLocks.byKey[lockKey]
	if lock == nil {
		lock = &localUploadLock{guard: make(chan struct{}, 1)}
		lock.guard <- struct{}{}
		localUploadLocks.byKey[lockKey] = lock
	}
	lock.users++
	localUploadLocks.Unlock()

	select {
	case <-ctx.Done():
		localUploadLocks.Lock()
		lock.users--
		if lock.users == 0 {
			delete(localUploadLocks.byKey, lockKey)
		}
		localUploadLocks.Unlock()
		return nil, ctx.Err()
	case <-lock.guard:
		return func() {
			lock.guard <- struct{}{}
			localUploadLocks.Lock()
			lock.users--
			if lock.users == 0 {
				delete(localUploadLocks.byKey, lockKey)
			}
			localUploadLocks.Unlock()
		}, nil
	}
}

type FileRecord struct {
	Filename string
	MimeType string
	Metadata map[string]any
}

func NewLocalFileStore(resolver *FileSystemResolver) *LocalFileStore {
	if resolver == nil {
		resolver = NewFileSystemResolver("")
	}
	return &LocalFileStore{
		resolver: resolver,
		buckets:  map[string]*blob.Bucket{},
	}
}

func (s *LocalFileStore) Resolver() *FileSystemResolver {
	return s.resolver
}

func (s *LocalFileStore) Upload(
	ctx context.Context,
	cfg DependencyConfig,
	orgID, guildID, agentID, filename string,
	content io.Reader,
	contentLength int64,
	contentType string,
	metadata map[string]any,
) error {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, agentID)
	if err != nil {
		return err
	}

	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	if contentLength < 0 {
		return fmt.Errorf("invalid content length")
	}
	cleanName, err := SanitizeFilename(filename)
	if err != nil {
		return err
	}
	key := objectKey(scope, cleanName)
	if scope.Protocol == "file" {
		release, err := acquireLocalUpload(ctx, scope, key)
		if err != nil {
			return err
		}
		defer release()
	}

	exists, err := s.Exists(ctx, cfg, orgID, guildID, agentID, filename)
	if err != nil {
		return err
	}
	if exists {
		return ErrFileAlreadyExists
	}

	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return err
	}
	meta := map[string]any{}
	for k, v := range metadata {
		meta[k] = v
	}
	meta["content_length"] = contentLength
	meta["content_type"] = contentType
	meta["uploaded_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata: %w", err)
	}

	writeCtx, abort := context.WithCancel(ctx)
	defer abort()
	// Ask the store not to overwrite an object written since the Exists check.
	// S3-compatible stores without conditional writes reject the header that
	// asks for this, so S3 writes keep relying on that check alone.
	writer, err := bucket.NewWriter(writeCtx, key, &blob.WriterOptions{IfNotExist: scope.Protocol != "s3"})
	if err != nil {
		return fmt.Errorf("failed to open file for writing: %w", err)
	}
	written, err := io.Copy(writer, content)
	if err != nil || written != contentLength {
		abort()
		_ = writer.Close()
		if err == nil {
			err = fmt.Errorf("content length changed during upload")
		}
		if gcerrors.Code(err) == gcerrors.FailedPrecondition {
			return ErrFileAlreadyExists
		}
		return fmt.Errorf("failed to write file: %w", err)
	}
	if err := writer.Close(); err != nil {
		if gcerrors.Code(err) == gcerrors.FailedPrecondition {
			return ErrFileAlreadyExists
		}
		return fmt.Errorf("failed to finalize file write: %w", err)
	}

	metaCtx, metaAbort := context.WithCancel(ctx)
	defer metaAbort()
	metaWriter, err := bucket.NewWriter(metaCtx, metaObjectKey(scope, cleanName), nil)
	if err != nil {
		s.deleteIncompleteUpload(bucket, key, metaObjectKey(scope, cleanName))
		return fmt.Errorf("failed to open metadata file for writing: %w", err)
	}
	if _, err := io.Copy(metaWriter, bytes.NewReader(metaBytes)); err != nil {
		metaAbort()
		_ = metaWriter.Close()
		s.deleteIncompleteUpload(bucket, key, metaObjectKey(scope, cleanName))
		return fmt.Errorf("failed to write metadata: %w", err)
	}
	if err := metaWriter.Close(); err != nil {
		s.deleteIncompleteUpload(bucket, key, metaObjectKey(scope, cleanName))
		return fmt.Errorf("failed to finalize metadata write: %w", err)
	}

	return nil
}

func (s *LocalFileStore) deleteIncompleteUpload(bucket *blob.Bucket, key, metaKey string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = bucket.Delete(cleanupCtx, metaKey)
	_ = bucket.Delete(cleanupCtx, key)
}

func (s *LocalFileStore) Exists(
	ctx context.Context,
	cfg DependencyConfig,
	orgID, guildID, agentID, filename string,
) (bool, error) {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, agentID)
	if err != nil {
		return false, err
	}
	cleanName, err := SanitizeFilename(filename)
	if err != nil {
		return false, err
	}
	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return false, err
	}
	return bucket.Exists(ctx, objectKey(scope, cleanName))
}

func (s *LocalFileStore) Read(
	ctx context.Context,
	cfg DependencyConfig,
	orgID, guildID, agentID, filename string,
) ([]byte, error) {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, agentID)
	if err != nil {
		return nil, err
	}
	cleanName, err := SanitizeFilename(filename)
	if err != nil {
		return nil, err
	}
	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return nil, err
	}

	key := objectKey(scope, cleanName)
	exists, err := bucket.Exists(ctx, key)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrFileNotFound
	}

	reader, err := bucket.NewReader(ctx, key, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	return io.ReadAll(reader)
}

func (s *LocalFileStore) List(
	ctx context.Context,
	cfg DependencyConfig,
	orgID, guildID, agentID string,
) ([]FileRecord, error) {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, agentID)
	if err != nil {
		return nil, err
	}
	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return nil, err
	}

	prefix := prefixWithSlash(scope.ObjectPath)
	iter := bucket.List(&blob.ListOptions{Prefix: prefix})
	results := make([]FileRecord, 0)

	for {
		obj, err := iter.Next(ctx)
		if errors.Is(err, iterator.Done) || errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if obj == nil {
			break
		}
		name := strings.TrimPrefix(obj.Key, prefix)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if strings.Contains(name, "/") {
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}

		meta, err := s.readMeta(ctx, bucket, scope, name)
		if err != nil {
			meta = map[string]any{}
		}

		contentType, _ := meta["content_type"].(string)
		if strings.TrimSpace(contentType) == "" {
			contentType = guessMimeType(name)
		}

		userMeta := map[string]any{}
		for k, v := range meta {
			if k == "content_type" {
				continue
			}
			userMeta[k] = v
		}
		var outMeta map[string]any
		if len(userMeta) > 0 {
			outMeta = userMeta
		}

		results = append(results, FileRecord{
			Filename: name,
			MimeType: contentType,
			Metadata: outMeta,
		})
	}

	return results, nil
}

func (s *LocalFileStore) Delete(
	ctx context.Context,
	cfg DependencyConfig,
	orgID, guildID, agentID, filename string,
) error {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, agentID)
	if err != nil {
		return err
	}
	cleanName, err := SanitizeFilename(filename)
	if err != nil {
		return err
	}
	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return err
	}

	key := objectKey(scope, cleanName)
	exists, err := bucket.Exists(ctx, key)
	if err != nil {
		return err
	}
	if !exists {
		return ErrFileNotFound
	}
	if err := bucket.Delete(ctx, key); err != nil {
		return err
	}

	metaKey := metaObjectKey(scope, cleanName)
	metaExists, err := bucket.Exists(ctx, metaKey)
	if err != nil {
		return err
	}
	if !metaExists {
		return fmt.Errorf("metadata not found for %s", cleanName)
	}
	if err := bucket.Delete(ctx, metaKey); err != nil {
		return err
	}

	return nil
}

// DeleteGuildPrefix deletes every object under the canonical organization and
// guild prefix for one configured filesystem backend. Sibling guild prefixes
// and objects outside Forge's canonical scope are never touched.
func (s *LocalFileStore) DeleteGuildPrefix(ctx context.Context, cfg DependencyConfig, orgID, guildID string) error {
	scope, err := s.resolver.ResolveScope(cfg, orgID, guildID, GuildGlobalScope)
	if err != nil {
		return err
	}
	scope.ObjectPath = path.Dir(scope.ObjectPath)
	prefix := prefixWithSlash(scope.ObjectPath)
	if prefix == "" || prefix == "/" || prefix == "./" {
		return fmt.Errorf("refusing to delete unsafe guild filesystem prefix")
	}
	bucket, err := s.openBucket(ctx, scope)
	if err != nil {
		return err
	}
	iter := bucket.List(&blob.ListOptions{Prefix: prefix})
	for {
		obj, nextErr := iter.Next(ctx)
		if errors.Is(nextErr, iterator.Done) || errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return fmt.Errorf("list guild filesystem prefix: %w", nextErr)
		}
		if obj != nil {
			if err := bucket.Delete(ctx, obj.Key); err != nil {
				return fmt.Errorf("delete guild filesystem object: %w", err)
			}
		}
	}
	if scope.Protocol == "file" {
		target := filepath.Clean(filepath.Join(scope.LocalRoot, filepath.FromSlash(scope.ObjectPath)))
		rel, err := filepath.Rel(filepath.Clean(scope.LocalRoot), target)
		if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("refusing to delete unsafe local guild directory")
		}
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("delete local guild directory: %w", err)
		}
	}
	return nil
}

func (s *LocalFileStore) readMeta(ctx context.Context, bucket *blob.Bucket, scope Scope, filename string) (map[string]any, error) {
	reader, err := bucket.NewReader(ctx, metaObjectKey(scope, filename), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, err
	}
	return meta, nil
}

func (s *LocalFileStore) openBucket(ctx context.Context, scope Scope) (*blob.Bucket, error) {
	s.mu.Lock()
	if b, ok := s.buckets[scope.BucketURL]; ok {
		s.mu.Unlock()
		return b, nil
	}
	s.mu.Unlock()

	bucket, err := openScopeBucket(ctx, scope)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.buckets[scope.BucketURL] = bucket
	s.mu.Unlock()
	return bucket, nil
}

// openScopeBucket opens a scope's bucket, creating a local folder first.
func openScopeBucket(ctx context.Context, scope Scope) (*blob.Bucket, error) {
	if scope.Protocol == "file" && scope.LocalRoot != "" {
		if err := ensureDir(scope.LocalRoot); err != nil {
			return nil, err
		}
	}
	return blob.OpenBucket(ctx, scope.BucketURL)
}

func ensureDir(path string) error {
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}
	return nil
}

func objectKey(scope Scope, filename string) string {
	return path.Join(scope.ObjectPath, filename)
}

func metaObjectKey(scope Scope, filename string) string {
	return objectKey(scope, "."+filename+".meta")
}

func prefixWithSlash(prefix string) string {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return ""
	}
	return strings.TrimSuffix(p, "/") + "/"
}

func guessMimeType(filename string) string {
	if ext := path.Ext(filename); ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	return "application/octet-stream"
}
