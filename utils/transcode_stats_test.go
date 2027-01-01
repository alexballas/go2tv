package utils

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"testing"
)

const statsFFmpegHeader = `Input #0, matroska,webm, from 'in.mkv':
  Duration: 00:00:06.02, start: -0.023000, bitrate: 2439 kb/s
  Stream #0:0: Video: hevc (Main 10), yuv420p10le(tv, bt2020nc/bt2020/smpte2084, progressive), 3840x2160 [SAR 1:1 DAR 16:9], 23.98 fps, 23.98 tbr, 1k tbn
  Stream #0:1(eng): Audio: ac3, 48000 Hz, 5.1(side), fltp, 448 kb/s (default)
  Stream #0:2(spa): Audio: aac (LC), 44100 Hz, mono, fltp
  Stream #0:3: Video: mjpeg (Baseline), yuvj420p(pc, bt470bg/unknown/unknown), 600x600, 90k tbr, 90k tbn (attached pic)
`

func parseStats(t *testing.T, stderr string) TranscodeInfo {
	t.Helper()
	stats := &TranscodeStats{}
	w := transcodeStatsWriter(WithTranscodeStats(t.Context(), stats), io.Discard)
	// Pipe reads split lines anywhere.
	for len(stderr) > 0 {
		n := min(7, len(stderr))
		if _, err := w.Write([]byte(stderr[:n])); err != nil {
			t.Fatalf("write: %v", err)
		}
		stderr = stderr[n:]
	}
	return stats.Info()
}

func TestTranscodeStatsParsesFFmpegOutput(t *testing.T) {
	tt := []struct {
		name, stderr         string
		inAudio, outVideo    string
		encoder              string
		copied, audioCopied  bool
		outWidth, inChannels int
		bitrate, speed       float64
		duplicated, dropped  int
	}{
		{
			name: "transcode of the second audio track",
			stderr: statsFFmpegHeader + `Stream mapping:
  Stream #0:0 -> #0:0 (hevc (native) -> h264 (h264_nvenc))
  Stream #0:2 -> #0:1 (aac (native) -> aac (native))
Output #0, mpegts, to 'pipe:1':
  Stream #0:0: Video: h264, yuv420p(tv, progressive), 1920x1080 [SAR 1:1 DAR 16:9], q=2-31, 23.98 fps, 90k tbn
  Stream #0:1(spa): Audio: aac (LC), 44100 Hz, stereo, fltp, 128 kb/s
frame=    0 fps=0.0 q=0.0 size=       0kB time=00:00:00.00 bitrate=N/A speed=   0x    ` + "\r" +
				`frame=   32 fps=0.0 q=28.0 size=      97kB time=00:00:03.39 bitrate= 233.8kbits/s dup=3 drop=1 speed=5.55x    ` + "\r",
			duplicated: 3, dropped: 1,
			inAudio: "aac", inChannels: 1, outVideo: "h264", outWidth: 1920, encoder: "h264_nvenc", bitrate: 233.8, speed: 5.55,
		},
		{
			name: "filter graph",
			stderr: statsFFmpegHeader + `Stream mapping:
  Stream #0:0 (hevc) -> null:default
  null:default -> Stream #0:0 (libx264)
  Stream #0:1 -> #0:1 (copy)
Output #0, hls, to 'stream.m3u8':
  Stream #0:0: Video: h264, yuv420p(tv, progressive), 1280x720, q=2-31, 23.98 fps, 24k tbn
  Stream #0:1(eng): Audio: ac3, 48000 Hz, 5.1(side), fltp, 448 kb/s (default)
`,
			inAudio: "ac3", inChannels: 6, outVideo: "h264", outWidth: 1280, encoder: "libx264", audioCopied: true,
		},
		{
			name: "remux prints its mapping last",
			stderr: statsFFmpegHeader + `Output #0, hls, to 'stream.m3u8':
  Stream #0:0: Video: hevc (Main 10) (hvc1 / 0x31637668), yuv420p10le(tv), 3840x2160, q=2-31, 23.98 fps, 90k tbn
  Stream #0:1(eng): Audio: ac3, 48000 Hz, 5.1(side), fltp, 448 kb/s (default)
Stream mapping:
  Stream #0:0 -> #0:0 (copy)
  Stream #0:1 -> #0:1 (copy)
`,
			inAudio: "ac3", inChannels: 6, outVideo: "hevc", outWidth: 3840, copied: true, audioCopied: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			info := parseStats(t, tc.stderr)
			in, out := info.Input, info.Output
			if in.Video == nil || in.Video.Codec != "hevc" || in.Video.Profile != "Main 10" || !in.Video.HDR() || in.Video.Height != 2160 || in.Video.FPS != 23.98 {
				t.Fatalf("input video = %+v", in.Video)
			}
			if len(in.Audio) != 1 || in.Audio[0].Codec != tc.inAudio || in.Audio[0].Channels != tc.inChannels {
				t.Fatalf("input audio = %+v, want only the track in use", in.Audio)
			}
			if out.Video == nil || out.Video.Codec != tc.outVideo || out.Video.Width != tc.outWidth || len(out.Audio) != 1 {
				t.Fatalf("output = %+v %+v", out.Video, out.Audio)
			}
			if info.Encoder != tc.encoder || info.Copied != tc.copied || info.AudioCopied != tc.audioCopied || info.Bitrate != tc.bitrate || info.Speed != tc.speed || info.Duplicated != tc.duplicated || info.Dropped != tc.dropped {
				t.Fatalf("info = %+v", info)
			}
		})
	}
}

// The wording is FFmpeg's: check the installed version still parses.
func TestTranscodeStatsFromRealTranscode(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	in := filepath.Join(t.TempDir(), "in.mkv")
	if out, err := exec.Command(ffmpeg, "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=1",
		"-f", "lavfi", "-i", "sine=d=1:r=44100", "-c:v", "mpeg4", "-c:a", "flac", in).CombinedOutput(); err != nil {
		t.Skipf("sample: %v: %s", err, out)
	}
	stats := &TranscodeStats{}
	var ff exec.Cmd
	err = ServeDLNATranscodedStream(WithTranscodeStats(context.Background(), stats), io.Discard, in, &ff, &TranscodeOptions{FFmpegPath: ffmpeg})
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	info := stats.Info()
	if info.Input.Video == nil || info.Input.Video.Codec != "mpeg4" || len(info.Input.Audio) != 1 || info.Input.Audio[0].Codec != "flac" {
		t.Fatalf("input = %+v", info.Input)
	}
	out := info.Output
	if out.FormatNames[0] != "mpegts" || out.Video == nil || out.Video.Codec != "h264" || out.Video.Width == 0 ||
		len(out.Audio) != 1 || out.Audio[0].Codec != "aac" || info.Encoder == "" || info.Copied {
		t.Fatalf("info = %+v, video %+v", info, out.Video)
	}
}
