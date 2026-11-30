package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/rustic-ai/forge/forge-go/filesystem"
)

const (
	maxUploadEnvelopeBytes int64 = 1 << 20
	maxUploadMetadataBytes int64 = 64 << 10
	uploadTempPrefix             = "forge-upload-"
)

type stagedFileUpload struct {
	file        *os.File
	filename    string
	contentType string
	metadata    map[string]any
	size        int64
}

type uploadInputError struct {
	status  int
	message string
}

func (e *uploadInputError) Error() string { return e.message }

func invalidUpload() error {
	return &uploadInputError{http.StatusBadRequest, "Invalid input: file and filename are required"}
}

func oversizedUpload() error {
	return &uploadInputError{http.StatusRequestEntityTooLarge, "File upload exceeds the configured size limit"}
}

func classifyUploadReadError(err error) error {
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		return oversizedUpload()
	}
	return invalidUpload()
}

func (s *Server) uploadTempDir() string {
	return filepath.Join(s.dataDir, "upload-tmp")
}

func (s *Server) ensureUploadTempDir() error {
	dir := s.uploadTempDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("temporary upload path is not a Forge-owned directory")
	}
	return nil
}

// PrepareUploadDirectory removes Forge-owned temporary uploads left by an
// earlier process. The configured data directory belongs to this Forge server.
func (s *Server) PrepareUploadDirectory() error {
	dir := s.uploadTempDir()
	if err := s.ensureUploadTempDir(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), uploadTempPrefix) || !entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) stageFileUpload(w http.ResponseWriter, r *http.Request) (_ *stagedFileUpload, err error) {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxFileUploadBytes+maxUploadEnvelopeBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, invalidUpload()
	}
	if err := s.ensureUploadTempDir(); err != nil {
		return nil, fmt.Errorf("prepare temporary upload: %w", err)
	}
	var staged *stagedFileUpload
	defer func() {
		if err != nil && staged != nil {
			_ = staged.file.Close()
			_ = os.Remove(staged.file.Name())
		}
	}()
	metadata := map[string]any{}
	seenMeta := false
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nil, classifyUploadReadError(nextErr)
		}
		_, disposition, dispositionErr := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if dispositionErr != nil {
			return nil, invalidUpload()
		}
		switch part.FormName() {
		case "file":
			// FileName keeps only the base name, as Forge 0.8.1 did.
			filename := part.FileName()
			if staged != nil || strings.TrimSpace(filename) == "" {
				return nil, invalidUpload()
			}
			if _, nameErr := filesystem.SanitizeFilename(filename); nameErr != nil || filename == "." {
				return nil, &uploadInputError{http.StatusBadRequest, "invalid filename"}
			}
			file, createErr := os.CreateTemp(s.uploadTempDir(), uploadTempPrefix)
			if createErr != nil {
				return nil, fmt.Errorf("stage file upload: %w", createErr)
			}
			staged = &stagedFileUpload{file: file, filename: filename, contentType: strings.TrimSpace(part.Header.Get("Content-Type"))}
			if staged.contentType == "" {
				staged.contentType = "application/octet-stream"
			}
			staged.size, nextErr = io.CopyN(file, part, s.maxFileUploadBytes)
			if nextErr == nil {
				var extra [1]byte
				_, nextErr = io.ReadFull(part, extra[:])
				if nextErr == nil {
					return nil, oversizedUpload()
				}
			}
			if !errors.Is(nextErr, io.EOF) {
				var pathErr *os.PathError
				if errors.As(nextErr, &pathErr) {
					return nil, fmt.Errorf("write temporary upload: %w", nextErr)
				}
				return nil, classifyUploadReadError(nextErr)
			}
		case "file_meta":
			if seenMeta || disposition["filename"] != "" {
				return nil, invalidUpload()
			}
			seenMeta = true
			raw, readErr := io.ReadAll(io.LimitReader(part, maxUploadMetadataBytes+1))
			if readErr != nil {
				return nil, classifyUploadReadError(readErr)
			}
			if int64(len(raw)) > maxUploadMetadataBytes {
				return nil, oversizedUpload()
			}
			if strings.TrimSpace(string(raw)) != "" && json.Unmarshal(raw, &metadata) != nil {
				return nil, &uploadInputError{http.StatusBadRequest, "Invalid file metadata"}
			}
		default:
			// Forge 0.8.1 ignored other form fields, and uploaders may send
			// their own; read past them. The body size limit still applies.
			if _, drainErr := io.Copy(io.Discard, part); drainErr != nil {
				return nil, classifyUploadReadError(drainErr)
			}
		}
		if closeErr := part.Close(); closeErr != nil {
			return nil, classifyUploadReadError(closeErr)
		}
	}
	if staged == nil {
		return nil, invalidUpload()
	}
	// MultipartReader stops at the closing boundary; count any trailing bytes too.
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return nil, classifyUploadReadError(err)
	}
	staged.metadata = metadata
	if _, err := staged.file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind temporary upload: %w", err)
	}
	return staged, nil
}
