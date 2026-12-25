package utils

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Real -version first lines: distro, BtbN tag, gyan release, gyan git, master.
func TestParseFFmpegVersion(t *testing.T) {
	tt := []struct {
		line         string
		major, minor int
		ok           bool
	}{
		{line: "ffmpeg version 4.4.2-0ubuntu0.22.04.1 Copyright (c) 2000-2021 the FFmpeg developers", major: 4, minor: 4, ok: true},
		{line: "ffmpeg version n8.1.2-50-g1a748fe2cd Copyright (c) 2000-2026 the FFmpeg developers", major: 8, minor: 1, ok: true},
		{line: "ffmpeg version 7.1-full_build-www.gyan.dev Copyright (c) 2000-2024 the FFmpeg developers", major: 7, minor: 1, ok: true},
		{line: "ffmpeg version 2025-01-15-git-4f3c9f2f03-full_build-www.gyan.dev Copyright (c) 2000-2025"},
		{line: "ffmpeg version N-117000-g0123456789 Copyright (c) 2000-2026 the FFmpeg developers"},
	}
	for _, tc := range tt {
		t.Run(tc.line, func(t *testing.T) {
			major, minor, ok := parseFFmpegVersion(tc.line)
			if major != tc.major || minor != tc.minor || ok != tc.ok {
				t.Fatalf("parse = %d.%d %v, want %d.%d %v", major, minor, ok, tc.major, tc.minor, tc.ok)
			}
		})
	}
}

func TestCheckFFmpegTimesOutHungExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 300\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const timeout = 200 * time.Millisecond
	started := time.Now()
	err := checkFFmpeg(t.Context(), path, timeout)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung validation: %v, want deadline exceeded", err)
	}
	if time.Since(started) > timeout+2*time.Second {
		t.Fatal("validation did not reap the hung executable promptly")
	}
}
