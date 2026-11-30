package command

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServerFileUploadLimitFlag(t *testing.T) {
	flag := ServerCmd.Flags().Lookup("max-file-upload-bytes")
	require.NotNil(t, flag)
	require.Equal(t, "104857600", flag.DefValue)
	previous := serverMaxFileUploadBytes
	t.Cleanup(func() { serverMaxFileUploadBytes = previous })
	for _, limit := range []int64{0, -1} {
		serverMaxFileUploadBytes = limit
		require.ErrorContains(t, ServerCmd.PreRunE(ServerCmd, nil), "must be positive")
	}
}
