package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const videoSyncProbeTimeout = 10 * time.Second

// videoSync corrects a picture FFmpeg times later than its sound.
type videoSync struct {
	// delay is how late it is in seconds, 0 for most media.
	delay float64
	// origin is the container start time, which -copyts output keeps.
	origin float64
}

// filter moves the picture back to its sound. It comes first in a chain, so
// subtitles are drawn on the right frames. Frames before start, the first
// output time, are dropped: the encoder would show them there, late again.
// Frames from end on are dropped too, unless it is 0.
func (v videoSync) filter(start, end float64) string {
	if v.delay <= 0 {
		return ""
	}
	filter := fmt.Sprintf("setpts=PTS-round(%.6f/TB),trim=start=%.6f", v.delay, start)
	if end > 0 {
		filter += fmt.Sprintf(":end=%.6f", end)
	}
	return filter
}

// reorderRoom is how many frames copyTimesArgs decodes ahead: B-frame
// pyramids need 2 or 3.
const reorderRoom = 3

// copyTimesArgs gives copied H.264 the presentation times its container
// lacks, from the picture order in the stream. A B-frame is shown before the
// frames it refers to, so decoding must run lead seconds ahead. It gets there
// over the first frames: starting ahead would delay the sound by an edit
// list, which players need not honor. The finer time base makes room for
// that; setts can set one itself, but its units differ between versions.
// nil without a lead or before FFmpeg 6.0, which shows B-frames in decode
// order.
func copyTimesArgs(ffmpegPath string, lead float64) []string {
	if lead <= 0 || !ffmpegBSFAvailable(ffmpegPath, "dts2pts") || !ffmpegBSFAvailable(ffmpegPath, "setts") {
		return nil
	}
	return []string{
		"-time_base:v", "1:90000",
		"-bsf:v", fmt.Sprintf(`dts2pts,setts=dts=DTS-min(%.6f\,0.75*(DTS-STARTDTS)*TB)/TB:pts=PTS`, lead),
	}
}

// noPTSContainer names a container that stores no presentation times: AVI,
// or MKV in its Video for Windows mode (old AVI converters), which in
// practice alone gives H.264 a codec tag there. Empty for any other.
func noPTSContainer(s *MediaStreams) string {
	switch {
	case slices.Contains(s.FormatNames, "avi"):
		return "AVI"
	case slices.Contains(s.FormatNames, "matroska") && s.Video.Tag != "":
		return "VFW MKV"
	default:
		return ""
	}
}

// videoDelay is how late FFmpeg times the decoded picture, in seconds.
// Without presentation times it uses the decode times, which run ahead by
// the reorder depth. mpv and mkvmerge correct it the same way.
func videoDelay(s *MediaStreams) float64 {
	if s.Video == nil || s.Video.FPS <= 0 || noPTSContainer(s) == "" {
		return 0
	}
	return float64(s.Video.ReorderFrames) / s.Video.FPS
}

// mayLackPTS reports, by name, an input that noPTSContainer may apply to.
// Android descriptors can have no extension; a path without one may be a
// FIFO, which a probe would drain.
func mayLackPTS(input any, in string) bool {
	name := in
	f, opened := input.(*os.File)
	switch {
	case opened:
		name = f.Name()
	case isHTTPInput(in):
		if u, err := url.Parse(in); err == nil {
			name = u.Path
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".avi", ".divx", ".mkv":
		return true
	case "":
		return opened
	default:
		return false
	}
}

// probeVideoSync probes the correction a transcode of in needs. Media that
// cannot need one is not read; pipes cannot be. A failed probe corrects
// nothing.
func probeVideoSync(ctx context.Context, ffmpegPath string, input any, in string, logger *slog.Logger) videoSync {
	if in == "pipe:0" || !mayLackPTS(input, in) {
		return videoSync{}
	}
	v, err := runVideoSyncProbe(ctx, ffmpegPath, input, in)
	if err != nil && logger != nil {
		logger.DebugContext(ctx, "transcode picture sync probe failed", "error", err)
	}
	return v
}

func runVideoSyncProbe(ctx context.Context, ffmpegPath string, input any, in string) (videoSync, error) {
	ffprobePath, err := ResolveFFprobePath(ffmpegPath)
	if err != nil {
		return videoSync{}, fmt.Errorf("video sync: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, videoSyncProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobePath, "-loglevel", "error", "-show_streams", "-show_format", "-of", "json", in)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	if err := mediaProbeStdin(cmd, input, in); err != nil {
		return videoSync{}, fmt.Errorf("video sync: %w", err)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return videoSync{}, ctx.Err()
	}
	if err != nil {
		return videoSync{}, fmt.Errorf("video sync: %w", err)
	}
	streams, err := parseMediaStreams(out)
	if err != nil {
		return videoSync{}, fmt.Errorf("video sync: %w", err)
	}
	v := videoSync{delay: videoDelay(streams)}
	var info struct {
		Format struct {
			StartTime string `json:"start_time"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return videoSync{}, fmt.Errorf("video sync: %w", err)
	}
	if start, err := strconv.ParseFloat(info.Format.StartTime, 64); err == nil {
		v.origin = start
	}
	return v, nil
}
