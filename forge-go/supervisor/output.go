package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
)

const agentOutputChunkSize = 64 * 1024

// drainAgentOutput must continue draining oversized lines so a child's log
// writes cannot block after a scanner token limit is reached.
func drainAgentOutput(input io.Reader, logger *slog.Logger, level slog.Level, source string, keep func(string)) {
	reader := bufio.NewReaderSize(input, agentOutputChunkSize)
	continued := false
	for {
		chunk, err := reader.ReadSlice('\n')
		fragmented := continued || errors.Is(err, bufio.ErrBufferFull)
		if len(chunk) > 0 {
			chunk = bytes.TrimSuffix(chunk, []byte("\n"))
			chunk = bytes.TrimSuffix(chunk, []byte("\r"))
			attrs := []any{"source", source}
			if fragmented {
				attrs = append(attrs, "log_fragment", true)
			}
			logger.Log(context.Background(), level, string(chunk), attrs...)
			if keep != nil {
				keep(string(chunk))
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continued = true
			continue
		}
		continued = false
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
				logger.Error("Failed to read agent output", "source", source, "error", err)
			}
			return
		}
	}
}
