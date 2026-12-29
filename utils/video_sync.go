package utils

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	videoSyncProbeTimeout = 10 * time.Second
	// videoSyncSlack covers container times rounded to milliseconds.
	videoSyncSlack = 0.002
)

// videoSync corrects a picture FFmpeg times later than its sound.
type videoSync struct {
	// delay is how late it is in seconds, 0 for most media.
	delay float64
	// from is the container time the picture is late from, 0 for all of it.
	from float64
	// origin is the container start time, which -copyts output keeps.
	origin float64
}

// filter moves the picture back to its sound. It comes first in a chain, so
// subtitles are drawn on the right frames. Frames before the output start are
// dropped: the encoder would show them there, late again. seek is where the
// transcode starts.
func (v videoSync) filter(seek float64, copyTS bool) string {
	if v.delay <= 0 {
		return ""
	}
	var start float64
	if copyTS {
		start = v.origin + seek
	}
	pts := fmt.Sprintf("PTS-round(%.6f/TB)", v.delay)
	if v.from > 0 {
		// Filters count from the output start, -copyts from the container's.
		// Where the delay begins, MPEG-4 decoders repeat a frame to fill it:
		// it goes before the start, to be dropped.
		from := v.from - v.origin - seek + start - videoSyncSlack
		pts = fmt.Sprintf(`if(lt(T\,%.6f)\,PTS\,if(lt(T\,%.6f)\,-1000000/TB\,%s))`, from, from+v.delay, pts)
	}
	return fmt.Sprintf("setpts=%s,trim=start=%.6f", pts, start)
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
// order: AirPlayCheckCopy avoids such copies.
func copyTimesArgs(ffmpegPath string, lead float64) []string {
	if lead <= 0 || !ffmpegBSFAvailable(ffmpegPath, "dts2pts") || !ffmpegBSFAvailable(ffmpegPath, "setts") {
		return nil
	}
	return []string{
		"-time_base:v", "1:90000",
		"-bsf:v", fmt.Sprintf(`dts2pts,setts=dts=DTS-min(%.6f\,0.75*(DTS-STARTDTS)*TB)/TB:pts=PTS`, lead),
	}
}

// AirPlayCheckCopy decides again when d, the decision for in, copies video
// that would judder: with B-frames that start late and FFmpeg before 6.0,
// which cannot time them. input is what FFmpeg would read; it stays open.
func AirPlayCheckCopy(ctx context.Context, ffmpegPath string, input any, in AirPlayDecisionInput, d AirPlayDecision) AirPlayDecision {
	if d.DecodeLead <= 0 || copyTimesArgs(ffmpegPath, d.DecodeLead) != nil {
		return d
	}
	input, name, err := airPlayFFmpegInput(ffmpegPath, input)
	if err != nil || probeVideoSync(ctx, ffmpegPath, input, name, nil).delay <= 0 {
		return d
	}
	in.LateBFrames = true
	return AirPlayDecide(in)
}

// decodeLead is the lead of copyTimesArgs, 0 for media that needs none.
func decodeLead(s *MediaStreams) float64 {
	if !mayReorderLate(s) || s.Video.Codec != "h264" {
		return 0
	}
	return reorderRoom / cmp.Or(s.Video.FPS, 25)
}

// mayReorderLate reports video without presentation times that may have
// B-frames later than the probe saw.
func mayReorderLate(s *MediaStreams) bool {
	return s.Video != nil && s.Video.ReorderFrames == 0 && noPTSContainer(s) != "" &&
		(s.Video.Codec == "h264" || s.Video.Codec == "mpeg4")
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

// stdinPath opens an open file handed over as stdin anew: FFmpeg before 6.0
// has no fd: and cannot seek pipe:0.
const stdinPath = "/dev/stdin"

// probeVideoSync probes the correction a transcode of in needs. Media that
// cannot need one is not read; pipes cannot be, unless input is a file. A
// failed probe corrects nothing.
func probeVideoSync(ctx context.Context, ffmpegPath string, input any, in string, logger *slog.Logger) videoSync {
	if !mayLackPTS(input, in) {
		return videoSync{}
	}
	if in == "pipe:0" {
		f, ok := input.(*os.File)
		if !ok || runtime.GOOS == "windows" {
			return videoSync{}
		}
		at, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return videoSync{}
		}
		// FFmpeg reads the same file next, from where it is.
		defer func() { _, _ = f.Seek(at, io.SeekStart) }()
		in = stdinPath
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
	// Sampling a torrent would download pieces all over it.
	if mayReorderLate(streams) && !isHTTPInput(in) {
		late, err := findLateDelay(v.origin, v.origin+streams.Duration, func(at []float64) ([]delaySample, error) {
			samples, err := sampleVideoDelay(ctx, ffprobePath, input, in, at...)
			if err != nil || len(samples) > 1 {
				return samples, err
			}
			// Old FFmpeg (4.4) decodes the first of several intervals only.
			samples = nil
			for _, t := range at {
				one, err := sampleVideoDelay(ctx, ffprobePath, input, in, t)
				if err != nil {
					return nil, err
				}
				samples = append(samples, one...)
			}
			return samples, nil
		})
		if err != nil {
			return v, fmt.Errorf("video sync: %w", err)
		}
		v.delay, v.from = late.delay, late.key
	}
	return v, nil
}

const (
	delaySamples = 10
	// delaySamplePackets outnumber the frames H.264 decoders hold back in
	// practice.
	delaySamplePackets = 12
	// delayRounds narrow the samples tenfold each: hours to one keyframe.
	delayRounds = 6
)

// delaySample is how late FFmpeg times the picture decoded from a keyframe.
// Times are container times in seconds.
type delaySample struct{ key, delay float64 }

// findLateDelay finds the keyframe between start and end where the picture
// falls behind when B-frames start later than the probe saw, e.g. a film
// joined to an intro: the decoder starts holding frames back there and keeps
// doing so. sample measures from the keyframes before the given times. The
// zero sample means the picture is on time.
//
// Deriving the times instead (dts2pts on the input) is no option: FFmpeg
// ends the transcode at the first frame it cannot parse.
func findLateDelay(start, end float64, sample func(at []float64) ([]delaySample, error)) (delaySample, error) {
	var found delaySample
	// The probe saw the start: the picture is on time there.
	probed := start
	late := func(s delaySample) bool { return s.delay > 0 && s.key > probed }
	for round := range delayRounds {
		// The last time is just before end, for the keyframe preceding it.
		at := make([]float64, delaySamples)
		for i := range at {
			at[i] = max(start+(end-start)*float64(i+1)/delaySamples-0.001, 0)
		}
		samples, err := sample(at)
		if err != nil {
			return delaySample{}, err
		}
		first := slices.IndexFunc(samples, late)
		if round == 0 && (first < 0 || !slices.ContainsFunc(samples[first+1:], late)) {
			// One late sample alone is a damaged keyframe.
			return delaySample{}, nil
		}
		if first < 0 {
			first = len(samples)
		}
		from, to := start, end
		if first > 0 {
			from = max(from, samples[first-1].key)
		}
		if first < len(samples) {
			found.key = samples[first].key
			to = found.key
		}
		for _, s := range samples[first:] {
			// Samples can only read too long: where a keyframe's first
			// B-frames refer to the frames before it, or its headers are new.
			if late(s) && (found.delay == 0 || s.delay < found.delay) {
				found.delay = s.delay
			}
		}
		if from == start && to == end {
			// No keyframe in between.
			break
		}
		start, end = from, to
	}
	return found, nil
}

// sampleVideoDelay decodes a few frames from the keyframe before each time.
// The first frame out is the keyframe, timed when the decoder let it go.
func sampleVideoDelay(ctx context.Context, ffprobePath string, input any, in string, at ...float64) ([]delaySample, error) {
	intervals := make([]string, len(at))
	for i, t := range at {
		intervals[i] = fmt.Sprintf("%.6f%%+#%d", t, delaySamplePackets)
	}
	cmd := exec.CommandContext(ctx, ffprobePath, "-loglevel", "error", "-select_streams", "V:0",
		"-read_intervals", strings.Join(intervals, ","),
		"-show_entries", "packet=dts_time,flags:frame=best_effort_timestamp_time", "-of", "compact", in)
	setSysProcAttr(cmd)
	cmd.WaitDelay = time.Second
	if err := mediaProbeStdin(cmd, input, in); err != nil {
		return nil, fmt.Errorf("sampleVideoDelay: %w", err)
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("sampleVideoDelay: %w", err)
	}
	return parseDelaySamples(out), nil
}

// parseDelaySamples reads "packet|dts_time=8.0|flags=K__" and
// "frame|best_effort_timestamp_time=8.08" lines, delaySamplePackets packets
// for each sample. Samples without a decoded keyframe are left out.
func parseDelaySamples(out []byte) []delaySample {
	var samples []delaySample
	var key, last float64
	packets, waiting := 0, false
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		section, rest, _ := strings.Cut(scanner.Text(), "|")
		var at float64
		var err error
		keyframe := false
		for field := range strings.SplitSeq(rest, "|") {
			switch name, value, _ := strings.Cut(field, "="); name {
			case "dts_time", "best_effort_timestamp_time":
				at, err = strconv.ParseFloat(value, 64)
			case "flags":
				keyframe = strings.HasPrefix(value, "K")
			}
		}
		if err != nil {
			continue
		}
		switch section {
		case "packet":
			if packets == delaySamplePackets || at < last {
				packets = 0
			}
			if packets == 0 {
				key, waiting = at, keyframe
			}
			packets, last = packets+1, at
		case "frame":
			if waiting {
				samples = append(samples, delaySample{key: key, delay: max(at-key, 0)})
				waiting = false
			}
		}
	}
	return samples
}
