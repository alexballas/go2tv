package utils

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
)

// Bound output to 1080p without upscaling, with even dimensions for H.264.
const softwareTranscodeScaleFilter = "scale='min(1920,iw)':'min(1080,ih)':force_original_aspect_ratio=decrease,scale=trunc(iw/2)*2:trunc(ih/2)*2"

var (
	ffmpegFilterCache sync.Map
	ffmpegOptionCache sync.Map
)

// subtitleBurnFilter builds the ffmpeg "subtitles" filter used to burn
// subtitles into the video. It returns "" when no subtitles are configured or
// the ffmpeg build lacks the filter, and an error when the subtitle file's
// charset can't be detected.
func subtitleBurnFilter(ffmpegPath, subsPath string, size SubtitleSize, fontsDir ...string) (string, error) {
	if subsPath == "" || !ffmpegFilterAvailable(ffmpegPath, "subtitles") {
		return "", nil
	}

	charenc, err := getCharDet(subsPath)
	if err != nil {
		return "", err
	}

	forceStyle := subtitleBurnStyle(size)
	if styledSubtitlePath(subsPath) {
		forceStyle = ""
		if len(fontsDir) > 0 && fontsDir[0] != "" {
			forceStyle = fmt.Sprintf(":fontsdir='%s'", escapeFFmpegPath(fontsDir[0]))
		}
	}
	escapedPath := escapeFFmpegPath(subsPath)

	if charenc == "UTF-8" {
		return fmt.Sprintf("subtitles='%s'%s", escapedPath, forceStyle), nil
	}

	return fmt.Sprintf("subtitles='%s':charenc=%s%s", escapedPath, charenc, forceStyle), nil
}

func subtitleBurnStyle(size SubtitleSize) string {
	fontSize := 24
	switch size {
	case SubtitleSizeSmall:
		fontSize = 20
	case SubtitleSizeLarge:
		fontSize = 30
	}

	return fmt.Sprintf(":force_style='FontSize=%d,Outline=1'", fontSize)
}

func ffmpegFilterAvailable(ffmpegPath, name string) bool {
	key := ffmpegPath + "|" + name
	if cached, ok := ffmpegFilterCache.Load(key); ok {
		return cached.(bool)
	}

	filters, err := ffmpegFilterSet(ffmpegPath)
	if err != nil {
		return true
	}

	_, ok := filters[name]
	ffmpegFilterCache.Store(key, ok)
	return ok
}

func ffmpegFilterSet(ffmpegPath string) (map[string]struct{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), transcodeEncoderProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-filters")
	setSysProcAttr(cmd)

	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ffmpeg -filters timeout after %s", transcodeEncoderProbeTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("ffmpeg -filters failed: %w", err)
	}

	filters := make(map[string]struct{})
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		filters[fields[1]] = struct{}{}
	}

	return filters, nil
}

// ffmpegOptionAvailable reports whether the FFmpeg build knows the command
// line option name (without the dash). Unlike filters, probe failures
// report false: FFmpeg exits on unknown options.
func ffmpegOptionAvailable(ffmpegPath, name string) bool {
	return ffmpegHelpOptionAvailable(ffmpegPath, "long", name)
}

// ffmpegBSFAvailable reports whether the FFmpeg build has the bitstream
// filter name. Probe failures report false: FFmpeg exits on unknown ones.
func ffmpegBSFAvailable(ffmpegPath, name string) bool {
	key := ffmpegPath + "|bsf|" + name
	if cached, ok := ffmpegOptionCache.Load(key); ok {
		return cached.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), transcodeEncoderProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-bsfs")
	setSysProcAttr(cmd)
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return false
	}
	ok := slices.Contains(strings.Fields(string(out)), name)
	ffmpegOptionCache.Store(key, ok)
	return ok
}

// ffmpegMuxerOptionAvailable reports whether the FFmpeg muxer has the
// private option name (without the dash).
func ffmpegMuxerOptionAvailable(ffmpegPath, muxer, name string) bool {
	return ffmpegHelpOptionAvailable(ffmpegPath, "muxer="+muxer, name)
}

// ffmpegHelpOptionAvailable looks for option name in ffmpeg -h topic.
func ffmpegHelpOptionAvailable(ffmpegPath, topic, name string) bool {
	key := ffmpegPath + "|" + topic + "|" + name
	if cached, ok := ffmpegOptionCache.Load(key); ok {
		return cached.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), transcodeEncoderProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-h", topic)
	setSysProcAttr(cmd)
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return false
	}
	ok := ffmpegHelpHasOption(string(out), name)
	ffmpegOptionCache.Store(key, ok)
	return ok
}

// ffmpegHelpHasOption finds "-name" opening a line of ffmpeg -h output.
func ffmpegHelpHasOption(help, name string) bool {
	for line := range strings.SplitSeq(help, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "-"+name {
			return true
		}
	}
	return false
}
