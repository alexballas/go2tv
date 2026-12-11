package utils

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"go2tv.app/go2tv/v2/internal/processutil"
)

const transcodeReapTimeout = 5 * time.Second

type countingWriter struct {
	w       io.Writer
	n       int64
	onError func(error)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil && c.onError != nil {
		c.onError(err)
	}
	return n, err
}

func runFFmpegTranscode(
	ctx context.Context,
	ff *exec.Cmd,
	input any,
	in string,
	w io.Writer,
	args []string,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// A failed stdout copy can leave FFmpeg blocked on its full pipe forever.
	// Cancel and reap the child promptly when the renderer closes the stream.
	cw := &countingWriter{w: w, onError: cancel}
	err := runFFmpegProcess(ctx, ff, input, in, cw, args)
	return cw.n, err
}

// runFFmpegToDir runs FFmpeg that writes its own output files (HLS).
func runFFmpegToDir(ctx context.Context, ff *exec.Cmd, input any, in string, args []string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return runFFmpegProcess(ctx, ff, input, in, io.Discard, args)
}

// runFFmpegProcess starts FFmpeg, kills its tree when ctx ends and reaps it.
// Failures carry the stderr tail; cancellation returns context.Cause(ctx).
func runFFmpegProcess(ctx context.Context, ff *exec.Cmd, input any, in string, stdout io.Writer, args []string) error {
	cmd := exec.Command(args[0], args[1:]...)
	setSysProcAttr(cmd)

	*ff = *cmd
	switch in {
	case "fd:":
		// The child reads fd 0 directly and shares its offset, so rewind to
		// keep retries (e.g. hardware -> software encoder) deterministic.
		f := input.(*os.File)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind ffmpeg input: %w", err)
		}
		ff.Stdin = f
	case "pipe:0":
		ff.Stdin = input.(io.Reader)
	}

	// Jobs may log for hours; keep only the tail errors report.
	stderr := &tailWriter{limit: ffmpegStderrKeep}
	ff.Stdout = stdout
	ff.Stderr = stderr

	if err := processutil.Start(ff); err != nil {
		return fmt.Errorf("%w: %s", err, tailFFmpegStderr(strings.TrimSpace(stderr.String())))
	}

	done := make(chan error, 1)
	go func() {
		err := ff.Wait()
		processutil.Release(ff)
		done <- err
	}()

	select {
	case <-ctx.Done():
		_ = processutil.Kill(ff)
		// Kill reaches the whole tree; the bound covers a tree it could not
		// contain, so a request never outlives its cancellation for long.
		select {
		case <-done:
		case <-time.After(transcodeReapTimeout):
		}
		return context.Cause(ctx)
	case err := <-done:
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return fmt.Errorf("%w: %s", err, tailFFmpegStderr(strings.TrimSpace(stderr.String())))
		}
		return nil
	}
}

// ffmpegStderrKeep bounds retained stderr; errors show ffmpegStderrTail.
const ffmpegStderrKeep = 4 << 10

// tailWriter keeps the last limit bytes. exec copies stderr from a single
// goroutine and String is read after Wait, so it needs no lock.
type tailWriter struct {
	buf   []byte
	limit int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailWriter) String() string { return string(t.buf) }

// Only retry replayable input before any bytes reach the renderer. Even a
// container header makes a restart unsafe on the same HTTP response.
func runTranscodeWithFallback(
	ctx context.Context, ff *exec.Cmd, input any, in string, w io.Writer,
	plan videoEncoderPlan, profile videoEncoderProfile, hw string,
	buildArgs func(videoEncoderPlan, string) []string, logger *slog.Logger,
) error {
	return runWithEncoderFallback(ctx, in, plan, profile, hw, buildArgs, logger, func(args []string) (bool, error) {
		written, err := runFFmpegTranscode(ctx, ff, input, in, w, args)
		return written != 0, err
	})
}

// runWithEncoderFallback retries hardware decode -> software decode ->
// software encode while a failed attempt produced nothing a receiver saw.
func runWithEncoderFallback(
	ctx context.Context, in string,
	plan videoEncoderPlan, profile videoEncoderProfile, hw string,
	buildArgs func(videoEncoderPlan, string) []string, logger *slog.Logger,
	attempt func(args []string) (produced bool, err error),
) error {
	for {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		decoder := hw
		if decoder == "" {
			decoder = "software"
		}
		args := buildArgs(plan, hw)
		if logger != nil {
			// This is the requested backend; FFmpeg may internally use software
			// for codecs unsupported by the selected hardware decoder.
			logger.DebugContext(ctx, "transcode attempt", "profile", profile, "requested_decoder", decoder, "encoder", plan.codec, "args", args)
		}
		produced, err := attempt(args)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err == nil || in == "pipe:0" || produced {
			return err
		}
		failedEncoder := plan.codec
		var nextAction string
		switch {
		case hw != "":
			hw = ""
			nextAction = "software_decode"
		case plan.hardware && profile != videoEncoderProfileAirPlayHDR:
			available, checkErr := ffmpegVideoEncoderSet(args[0])
			if checkErr != nil {
				return fmt.Errorf("software encoder fallback: %w", checkErr)
			}
			software, checkErr := transcodeSoftwareEncoderIfAvailable(profile, available)
			if checkErr != nil {
				return fmt.Errorf("software encoder fallback after %v: %w", err, checkErr)
			}
			plan = software
			nextAction = "software_encode"
		default:
			return err
		}
		if logger != nil {
			// These identify the failed attempt, not a proven faulty component.
			logger.WarnContext(ctx, "transcode startup fallback", "failed_decoder", decoder, "failed_encoder", failedEncoder, "next_action", nextAction, "next_encoder", plan.codec, "error", err)
		}
	}
}
