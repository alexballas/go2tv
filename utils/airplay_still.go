package utils

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// stillVideoFPS keeps a still cheap to encode while seeks stay responsive.
const stillVideoFPS = 5

// stillVideoScale fits level 4.1 (1080p) and pads odd sizes to even ones, as
// 4:2:0 H.264 requires. JPEG full range becomes limited range.
const stillVideoScale = "scale=w='min(1920,iw)':h='min(1080,ih)':force_original_aspect_ratio=decrease:out_range=tv," +
	"pad=ceil(iw/2)*2:ceil(ih/2)*2,setsar=1"

// RenderStillVideo encodes the first frame of an image into an H.264 MP4 of
// length dur at outPath: AirPlay's play queue has no image support. input is
// a file path, http(s) URL or reader (Android content://); the caller keeps
// ownership of a reader. outPath appears only once complete.
func RenderStillVideo(ctx context.Context, ffmpegPath string, input any, dur time.Duration, outPath string) error {
	if ffmpegPath == "" || outPath == "" || dur <= 0 {
		return fmt.Errorf("RenderStillVideo: %w", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("RenderStillVideo: %w", err)
	}
	input, in, err := airPlayFFmpegInput(ffmpegPath, input)
	if err != nil {
		return fmt.Errorf("RenderStillVideo: %w", err)
	}
	plan, err := stillVideoEncoder(ffmpegPath)
	if err != nil {
		return fmt.Errorf("RenderStillVideo: %w", err)
	}
	err = writeAtomic(outPath, func(tmp string) error {
		var ff exec.Cmd
		return runFFmpegToDir(ctx, &ff, input, in, "", stillVideoArgs(ffmpegPath, in, dur, tmp, plan))
	})
	if err != nil {
		return fmt.Errorf("RenderStillVideo: %w", err)
	}
	return nil
}

// stillVideoEncoder prefers libx264; FFmpeg builds without it use the AirPlay
// transcode encoder (hardware).
func stillVideoEncoder(ffmpegPath string) (*videoEncoderPlan, error) {
	if _, err := exec.LookPath(ffmpegPath); err != nil {
		return nil, err
	}
	available, err := ffmpegVideoEncoderSet(ffmpegPath)
	if err != nil {
		return nil, err
	}
	if _, ok := available["libx264"]; ok {
		return nil, nil
	}
	plan, err := selectTranscodeVideoEncoder(ffmpegPath, videoEncoderProfileAirPlay)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

// stillVideoArgs renders the first frame (the loop filter also covers GIFs
// and pipes, where the image2 -loop option does not exist). plan nil means
// libx264, untuned: -tune stillimage (its deblock/AQ settings) made macOS
// receivers decode wrong colors.
func stillVideoArgs(ffmpegPath, in string, dur time.Duration, out string, plan *videoEncoderPlan) []string {
	args := []string{ffmpegPath, "-hide_banner", "-nostats", "-loglevel", "error"}
	tail := "format=yuv420p"
	if plan != nil {
		args = append(args, transcodeInputArgs(*plan, "")...)
		tail = plan.filterTail
	}
	fps := strconv.Itoa(stillVideoFPS)
	vf := joinVideoFilters("loop=loop=-1:size=1,settb=AVTB,setpts=N/"+fps+"/TB", stillVideoScale, tail)
	args = append(args,
		"-i", in,
		"-map", "0:v:0",
		"-an", "-sn", "-dn",
		"-vf", vf,
		"-r", fps,
		"-t", strconv.FormatFloat(dur.Seconds(), 'f', 3, 64),
	)
	if plan == nil {
		args = append(args, "-c:v", "libx264", "-profile:v", "high", "-level", "4.1", "-preset", "veryfast")
	} else {
		args = append(args, plan.codecArgs...)
	}
	return append(args, "-movflags", "+faststart", "-f", "mp4", "-y", out)
}

// writeAtomic lets run write a temp file beside outPath, then renames it, so
// HTTP readers never see a partial file.
func writeAtomic(outPath string, run func(tmp string) error) error {
	f, err := os.CreateTemp(filepath.Dir(outPath), "."+filepath.Base(outPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	err = run(tmp)
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, outPath)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
