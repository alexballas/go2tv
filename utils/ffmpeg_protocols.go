package utils

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

var ffmpegProtocolCache sync.Map

// stdinPath is the file handed over as stdin by path: unlike pipe:0, it seeks.
const stdinPath = "/dev/stdin"

// ffmpegInputForFile returns the ffmpeg input URL for media handed over as an
// open file descriptor. ffmpeg's pipe: protocol never seeks, even when fd 0 is
// a regular file, which breaks seeks and demuxing of e.g. MP4s with a trailing
// moov atom. The fd: protocol does seek; ffmpeg before 6.0 lacks it and gets
// the file by path. Only files that cannot seek are left to pipe:0.
func ffmpegInputForFile(ffmpegPath string, f *os.File) string {
	return ffmpegInputForFileContext(context.Background(), ffmpegPath, f)
}

func ffmpegInputForFileContext(ctx context.Context, ffmpegPath string, f *os.File) string {
	if _, err := f.Seek(0, io.SeekCurrent); err != nil {
		return "pipe:0"
	}
	if ffmpegInputProtocolAvailableContext(ctx, ffmpegPath, "fd") {
		return "fd:"
	}
	return filePathInput(runtime.GOOS, f)
}

// filePathInput is a path ffmpeg can open the seekable file f by, or pipe:0.
func filePathInput(goos string, f *os.File) string {
	if goos != "windows" {
		return stdinPath
	}
	// No path for stdin there: use the file's own if it still leads to it.
	name := f.Name()
	opened, err := f.Stat()
	if err != nil || !filepath.IsAbs(name) {
		return "pipe:0"
	}
	if named, err := os.Stat(name); err != nil || !os.SameFile(opened, named) {
		return "pipe:0"
	}
	return name
}

// underlyingOSFile returns the *os.File backing r, unwrapping reader wrappers
// (e.g. refyne's URI readers) that expose their inner reader via Unwrap.
func underlyingOSFile(r io.Reader) (*os.File, bool) {
	for r != nil {
		switch v := r.(type) {
		case *os.File:
			return v, true
		case interface{ Unwrap() io.ReadSeekCloser }:
			r = v.Unwrap()
		default:
			return nil, false
		}
	}

	return nil, false
}

func ffmpegInputProtocolAvailableContext(ctx context.Context, ffmpegPath, name string) bool {
	key := ffmpegPath + "|" + name
	if cached, ok := ffmpegProtocolCache.Load(key); ok {
		return cached.(bool)
	}

	protocols, err := ffmpegInputProtocolSetContext(ctx, ffmpegPath)
	if err != nil {
		return false
	}

	_, ok := protocols[name]
	ffmpegProtocolCache.Store(key, ok)
	return ok
}

func ffmpegInputProtocolSetContext(ctx context.Context, ffmpegPath string) (map[string]struct{}, error) {
	ctx, cancel := context.WithTimeout(ctx, transcodeEncoderProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-protocols")
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second

	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ffmpeg -protocols: %w", ctx.Err())
	}
	if err != nil {
		return nil, fmt.Errorf("ffmpeg -protocols failed: %w", err)
	}

	protocols := make(map[string]struct{})
	inInputSection := false
	for line := range strings.SplitSeq(string(out), "\n") {
		switch trimmed := strings.TrimSpace(line); {
		case strings.HasPrefix(trimmed, "Input:"):
			inInputSection = true
		case strings.HasPrefix(trimmed, "Output:"):
			inInputSection = false
		case inInputSection && trimmed != "":
			protocols[trimmed] = struct{}{}
		}
	}

	return protocols, nil
}
