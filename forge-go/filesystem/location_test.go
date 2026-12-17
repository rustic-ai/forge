package filesystem

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A store's location is shown and compared without its credentials or settings.
func TestLocationWithoutCredentials(t *testing.T) {
	cases := map[string]string{
		"s3://bucket/forge/logs?region=eu-west-1&endpoint=http://minio:9000": "s3://bucket/forge/logs",
		"s3://bucket": "s3://bucket",
		"gs://bucket/logs?credentials_file=/k.json": "gs://bucket/logs",
		"file:///var/lib/forge/logs/":               "file:///var/lib/forge/logs",
		"/var/lib/forge/logs":                       "file:///var/lib/forge/logs",
	}
	for in, want := range cases {
		got, err := LocationWithoutCredentials(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := LocationWithoutCredentials("ftp://host/x")
	assert.Error(t, err)
	_, err = LocationWithoutCredentials("")
	assert.Error(t, err)
}

func TestLocationScope_S3SettingsFromTheQuery(t *testing.T) {
	scope, err := locationScope("s3://bucket/forge/logs?region=eu-west-1&endpoint=http://minio:9000&force_path_style=true")
	require.NoError(t, err)
	assert.Equal(t, "forge/logs", scope.ObjectPath)
	assert.Contains(t, scope.BucketURL, "region=eu-west-1")
	assert.Contains(t, scope.BucketURL, "endpoint=")
	assert.Contains(t, scope.BucketURL, "s3ForcePathStyle=true")
}
