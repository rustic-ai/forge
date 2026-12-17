package filesystem

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"gocloud.dev/blob"
)

// OpenLocation opens the store a location names, with the blob opening Forge's filesystem uses: a
// local folder (a file:// URL or a plain path), an s3:// URL or a gs:// URL. Settings the
// filesystem dependency takes as storage options (region, endpoint, disable_ssl,
// force_path_style, project_id, credentials_file) come from the URL's query. It returns the bucket
// and the prefix every key lives under.
func OpenLocation(ctx context.Context, location string) (*blob.Bucket, string, error) {
	scope, err := locationScope(location)
	if err != nil {
		return nil, "", err
	}
	bucket, err := openScopeBucket(ctx, scope)
	if err != nil {
		return nil, "", err
	}
	return bucket, scope.ObjectPath, nil
}

// LocationWithoutCredentials is a location as it may be shown and compared: its scheme, bucket and
// path, without user information or query settings. A plain path becomes a file:// URL.
func LocationWithoutCredentials(location string) (string, error) {
	scope, err := locationScope(location)
	if err != nil {
		return "", err
	}
	if scope.Protocol == "file" {
		return (&url.URL{Scheme: "file", Path: filepath.ToSlash(scope.LocalRoot)}).String(), nil
	}
	parsed, err := url.Parse(scope.BucketURL)
	if err != nil {
		return "", err
	}
	out := url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	if scope.ObjectPath != "" && scope.ObjectPath != "." {
		out.Path = "/" + strings.TrimPrefix(scope.ObjectPath, "/")
	}
	return out.String(), nil
}

func locationScope(location string) (Scope, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return Scope{}, fmt.Errorf("no store location")
	}
	if !strings.Contains(location, "://") {
		root, err := filepath.Abs(location)
		if err != nil {
			return Scope{}, err
		}
		return locationFileScope(root), nil
	}
	parsed, err := url.Parse(location)
	if err != nil {
		return Scope{}, fmt.Errorf("invalid store location: %w", err)
	}
	options := map[string]any{}
	for key, values := range parsed.Query() {
		if len(values) > 0 {
			options[key] = values[0]
		}
	}
	switch strings.ToLower(parsed.Scheme) {
	case "file":
		root := parsed.Path
		if parsed.Host != "" && parsed.Host != "localhost" {
			root = "/" + parsed.Host + parsed.Path
		}
		if root == "" {
			return Scope{}, fmt.Errorf("store location %q names no folder", location)
		}
		return locationFileScope(filepath.Clean(filepath.FromSlash(root))), nil
	case "s3":
		scope, err := resolveS3Scope(parsed.Host+parsed.Path, options, "", "", "")
		if err != nil {
			return Scope{}, err
		}
		scope.ObjectPath = cleanPrefix(scope.ObjectPath)
		return scope, nil
	case "gs", "gcs":
		scope, err := resolveGCSScope(parsed.Host+parsed.Path, options, "", "", "")
		if err != nil {
			return Scope{}, err
		}
		scope.ObjectPath = cleanPrefix(scope.ObjectPath)
		return scope, nil
	default:
		return Scope{}, fmt.Errorf("unsupported store location scheme %q", parsed.Scheme)
	}
}

func locationFileScope(root string) Scope {
	scope := resolveFileScope(root, "", "", "")
	scope.ObjectPath = ""
	return scope
}

func cleanPrefix(prefix string) string {
	prefix = strings.Trim(path.Clean("/"+prefix), "/")
	if prefix == "." {
		return ""
	}
	return prefix
}
