package utils

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// FFmpegAtLeast reports whether ffmpeg is release major.minor or newer.
// Git builds and versions it cannot parse count as new: they track master.
func FFmpegAtLeast(ctx context.Context, ffmpeg string, major, minor int) bool {
	ctx, cancel := context.WithTimeout(ctx, ffmpegCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-version")
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	line, _, _ := bufio.NewReader(bytes.NewReader(out)).ReadLine()
	gotMajor, gotMinor, ok := parseFFmpegVersion(string(line))
	if !ok {
		return true
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// parseFFmpegVersion reads the release from "ffmpeg version 4.4.2-0ubuntu0"
// or a tagged build's "ffmpeg version n8.1.2-50-g1a748fe2cd".
func parseFFmpegVersion(line string) (major, minor int, ok bool) {
	v, found := strings.CutPrefix(line, "ffmpeg version ")
	if !found {
		return 0, 0, false
	}
	v = strings.TrimPrefix(v, "n")
	end := strings.IndexFunc(v, func(r rune) bool { return r != '.' && (r < '0' || r > '9') })
	if end >= 0 {
		v = v[:end]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return major, minor, true
}
