package ffconv

import (
	"context"
	"csust-got/log"
	"io"
	"os"
	"os/exec"
	"time"

	ff "github.com/u2takey/ffmpeg-go"
	"go.uber.org/zap"
)

// ConvertPipe2Pipe read media file from reader `r`
// return the converted data reader and a channel of run error
func (c *FFConv) ConvertPipe2Pipe(ctx context.Context, r io.Reader, inputStreamFunc StreamApply,
	outputArg ff.KwArgs, outputArgs ...ff.KwArgs) (io.ReadCloser, <-chan error) {

	input := inputStreamFunc(ff.Input("pipe:"))
	outputArgs = append([]ff.KwArgs{outputArg}, outputArgs...)

	pipeR, pipeW := io.Pipe()
	bufOut := NewReadBuffer(pipeR, 1*1024*1024)
	stderr := io.Discard
	var stderrCloser io.Closer
	if c.DebugFile != "" {
		f, err := os.OpenFile(c.DebugFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			stderr = f
			stderrCloser = f
		}
	}
	runner := input.Output("pipe:", outputArgs...).Silent(true).WithInput(r).WithOutput(pipeW, stderr)
	compiled := runner.Compile()
	if c.LogCmd {
		log.Info("ffmpeg command", zap.String("cmd", compiled.Path), zap.Strings("args", compiled.Args))
	}
	resultCh := make(chan error, 1)

	go func() {
		if stderrCloser != nil {
			defer func() {
				_ = stderrCloser.Close()
			}()
		}
		if err := ctx.Err(); err != nil {
			_ = pipeW.CloseWithError(err)
			resultCh <- err
			return
		}
		var args []string
		if len(compiled.Args) > 1 {
			args = compiled.Args[1:]
		}
		cmd := exec.CommandContext(ctx, compiled.Path, args...)
		cmd.Stdin = compiled.Stdin
		cmd.Stdout = compiled.Stdout
		cmd.Stderr = compiled.Stderr
		cmd.Dir = compiled.Dir
		cmd.Env = compiled.Env
		cmd.WaitDelay = 3 * time.Second

		stopPipe := context.AfterFunc(ctx, func() { _ = pipeW.CloseWithError(ctx.Err()) })
		err := cmd.Run()
		stopPipe()
		if err != nil {
			_ = pipeW.CloseWithError(err)
			resultCh <- err
			return
		}
		resultCh <- pipeW.Close()
	}()
	return bufOut, resultCh
}
