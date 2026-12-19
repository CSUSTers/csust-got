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

func TestConvertPipe2FileIsolatesRelativeTraversalOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ff := FFConv{TempDir: t.TempDir()}
	r, errCh := ff.ConvertPipe2File(ctx, bytes.NewReader(nil), NewPipeInputStream("webm"), "../escape.mp4")
	require.NotNil(t, r)
	t.Cleanup(func() { _ = r.Close() })
	impl := r.(*OutputFileReaderImpl)
	require.NotEmpty(t, impl.TempWorkDir)
	require.Equal(t, filepath.Join(impl.TempWorkDir, "escape.mp4"), impl.File)
	require.ErrorIs(t, <-errCh, context.Canceled)

	r2, errCh2 := ff.ConvertPipe2File(ctx, bytes.NewReader(nil), NewPipeInputStream("webm"), "..")
	require.Nil(t, r2)
	require.ErrorIs(t, <-errCh2, errInvalidOutputFilename)
}

func TestConvertPipe2PipeTimeoutUnblocksRead(t *testing.T) {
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
	r, errCh := ff.Convert2GifFromReader(ctx, bytes.NewReader(nil), "webm")
	defer func() { _ = r.Close() }()

	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r)
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("ConvertPipe2Pipe io.Copy deadlocked after context timeout")
	}
	require.Error(t, <-errCh)
}
