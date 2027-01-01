package utils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go2tv.app/go2tv/v3/internal/processutil"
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
	err := runFFmpegProcess(ctx, ff, input, in, "", cw, args, nil)
	return cw.n, err
}

// runFFmpegToDir runs FFmpeg that writes its own output files (HLS).
func runFFmpegToDir(ctx context.Context, ff *exec.Cmd, input any, in, dir string, args []string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return runFFmpegProcess(ctx, ff, input, in, dir, io.Discard, args, nil)
}

// runFFmpegProcess starts FFmpeg, kills its tree when ctx ends and reaps it.
// Failures carry the stderr tail; cancellation returns context.Cause(ctx).
// outputExists reports output FFmpeg wrote itself (HLS segments); stdout
// bytes always count as output. A non-empty dir is FFmpeg's working
// directory, so HLS outputs can be bare names (see airPlayHLSArgs.build).
func runFFmpegProcess(ctx context.Context, ff *exec.Cmd, input any, in, dir string, stdout io.Writer, args []string, outputExists func() bool) error {
	cmd := exec.Command(args[0], args[1:]...)
	setSysProcAttr(cmd)
	if dir != "" {
		cmd.Dir = dir
		// exec resolves a relative Path against Dir.
		if abs, err := filepath.Abs(cmd.Path); err == nil {
			cmd.Path = abs
		}
	}

	*ff = *cmd
	switch in {
	case "fd:", stdinPath:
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

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Jobs may log for hours; keep only the tail errors report.
	stderr := &tailWriter{limit: ffmpegStderrKeep}
	ff.Stdout = stdout
	ff.Stderr = stderr
	if slices.Contains(args, "-hwaccel") {
		// FFmpeg keeps running when the GPU cannot decode the input codec,
		// so the startup fallback would never see an exit. Stop it instead.
		guard := &hwDecodeGuard{tail: stderr, fail: cancel, outputExists: outputExists}
		ff.Stdout = guard.stdout(stdout)
		ff.Stderr = guard
	}
	ff.Stderr = transcodeStatsWriter(ctx, ff.Stderr)

	if err := processutil.Start(ff); err != nil {
		return fmt.Errorf("%w: %s", err, tailFFmpegStderr(stderr.String()))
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
			return fmt.Errorf("%w: %s", err, tailFFmpegStderr(stderr.String()))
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

// errHardwareDecodeFailed reports FFmpeg could not set up the requested
// hardware decoder for the input, e.g. AV1 on a GPU without AV1 decoding.
var errHardwareDecodeFailed = errors.New("hardware decoder cannot decode input")

// FFmpeg messages for a requested -hwaccel it cannot recover from. The AV1
// decoder has no software path and get_format failures are fatal, so FFmpeg
// logs errors for every frame and never exits. "hwaccel initialisation
// returned error" is left out: FFmpeg logs it before an internal software
// fallback that plays fine.
var hwDecodeFailureMarkers = [][]byte{
	[]byte("Failed to get pixel format"),
	[]byte("doesn't support hardware accelerated"),
	[]byte("but cannot be initialized"),
}

// hwDecodeLineLimit bounds a partial line held between writes.
const hwDecodeLineLimit = 1 << 10

// hwDecodeGuard fails the attempt on a fatal hardware decode error seen
// before any output, so the startup fallback can retry in software. Later
// errors are left alone: a restart would break a stream the receiver plays.
type hwDecodeGuard struct {
	tail         io.Writer
	fail         context.CancelCauseFunc
	outputExists func() bool

	line []byte // stderr goroutine only

	mu       sync.Mutex
	produced bool
	done     bool // failed or disarmed
	failed   bool
}

func (g *hwDecodeGuard) Write(p []byte) (int, error) {
	n, err := g.tail.Write(p)
	g.mu.Lock()
	done := g.done
	g.mu.Unlock()
	if done {
		g.line = nil
		return n, err
	}
	g.line = append(g.line, p...)
	for {
		i := bytes.IndexAny(g.line, "\r\n")
		if i < 0 {
			break
		}
		g.check(g.line[:i])
		g.line = g.line[i+1:]
	}
	if len(g.line) > hwDecodeLineLimit {
		g.check(g.line)
		g.line = g.line[:0]
	}
	return n, err
}

func (g *hwDecodeGuard) check(line []byte) {
	if !slices.ContainsFunc(hwDecodeFailureMarkers, func(m []byte) bool { return bytes.Contains(line, m) }) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return
	}
	g.done = true
	if g.produced || (g.outputExists != nil && g.outputExists()) {
		return
	}
	g.failed = true
	g.fail(fmt.Errorf("%w: %s", errHardwareDecodeFailed, bytes.TrimSpace(line)))
}

// stdout marks output as produced; after a failure it forwards nothing, so
// the receiver never sees bytes from an attempt that will be retried.
func (g *hwDecodeGuard) stdout(w io.Writer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		g.mu.Lock()
		if g.failed {
			g.mu.Unlock()
			return 0, errHardwareDecodeFailed
		}
		if len(p) > 0 {
			g.produced = true
		}
		g.mu.Unlock()
		return w.Write(p)
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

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
