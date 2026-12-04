package ffconv

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type trackingCloser struct {
	io.Reader
	closed bool
}

func (c *trackingCloser) Close() error {
	c.closed = true
	return nil
}

func TestReadBufferCloseClosesUnderlyingCloser(t *testing.T) {
	tc := &trackingCloser{Reader: bytes.NewBufferString("hello")}
	buf := NewReadBuffer(tc, 64)
	require.NoError(t, buf.Close())
	require.True(t, tc.closed)
}

func TestConvertPipe2FileRespectsCanceledContext(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ff := FFConv{}
	r, errCh := ff.ConvertPipe2File(ctx, bytes.NewReader(nil), NewPipeInputStream("webm"), "out.mp4")
	if r != nil {
		t.Cleanup(func() { _ = r.Close() })
	}

	err := <-errCh
	require.ErrorIs(t, err, context.Canceled)
}

func TestConvertPipe2FileKillsProcessOnContextTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub test is unix-only")
	}

	binDir := t.TempDir()
	stub := filepath.Join(binDir, "ffmpeg")
	require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	ff := FFConv{}
	r, errCh := ff.ConvertPipe2File(ctx, bytes.NewReader(nil), NewPipeInputStream("webm"), "out.mp4")
	if r != nil {
		t.Cleanup(func() { _ = r.Close() })
	}

	select {
	case err := <-errCh:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("ConvertPipe2File did not terminate ffmpeg after context timeout")
	}
}
