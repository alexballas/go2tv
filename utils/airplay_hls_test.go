package utils

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// argsHave reports whether seq appears contiguously in args.
func argsHave(args []string, seq ...string) bool {
	for i := range args {
		if i+len(seq) <= len(args) && slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

// A seek to or near the end must start early enough for playable output:
// FFmpeg seeked to the end writes nothing a receiver can play.
func TestAirPlayHLSSeek(t *testing.T) {
	tt := []struct {
		name     string
		sec      int
		duration float64
		want     int
	}{
		{name: "mid media", sec: 300, duration: 600.02, want: 300},
		{name: "at the end", sec: 600, duration: 600.02, want: 595},
		{name: "a second before the end", sec: 599, duration: 600.02, want: 595},
		{name: "past the end", sec: 700, duration: 600, want: 595},
		{name: "unknown duration", sec: 600, want: 600},
		{name: "media shorter than the tail", sec: 3, duration: 4, want: 0},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := AirPlayHLSSeek(tc.sec, tc.duration); got != tc.want {
				t.Fatalf("AirPlayHLSSeek(%d, %v) = %d, want %d", tc.sec, tc.duration, got, tc.want)
			}
		})
	}
}

func TestAirPlayHLSArgs(t *testing.T) {
	software := transcodeSoftwareEncoderPlan(videoEncoderProfileAirPlay)
	const deint = "bwdif=mode=send_frame:parity=auto:deint=interlaced"
	interlaced := AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", Deinterlace: true, AudioCopy: true, AudioCodec: "aac"}
	tt := []struct {
		name   string
		args   airPlayHLSArgs
		plan   videoEncoderPlan
		hw     string
		want   [][]string
		absent []string
	}{
		{
			name: "hevc remux copies video as hvc1 into fMP4",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "hvc1", AudioCopy: true, AudioCodec: "eac3", AudioChannels: 6}, track: 2},
			want: [][]string{
				{"-map", "0:V:0?", "-map", "0:a:1"},
				{"-c:v", "copy", "-tag:v", "hvc1"},
				{"-c:a", "copy"},
				{"-hls_playlist_type", "event", "-hls_flags", "independent_segments+temp_file", "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4"},
				{"-hls_segment_filename", "seg_%05d.m4s", "stream.m3u8"},
			},
			// aac_adtstoasc rejects E-AC-3; -strict would add dvvC to hvc1.
			absent: []string{"-ss", "-copyts", "-vf", "-bsf:a", "-strict", "-readrate"},
		},
		{
			// MPEG-TS carries ADTS AAC, which the fMP4 muxer refuses as is.
			name: "copied aac gets an audio specific config",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1", AudioCopy: true, AudioCodec: "aac", AudioChannels: 2}},
			want: [][]string{{"-c:a", "copy", "-bsf:a", "aac_adtstoasc"}},
		},
		{
			name: "dolby vision 5 copy writes the dvcC record",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "dvh1", AudioCopy: true, AudioCodec: "eac3"}},
			want: [][]string{{"-c:v", "copy", "-tag:v", "dvh1", "-strict", "unofficial"}},
		},
		{
			name: "paced copy reads ahead of playback, not at disk speed",
			args: airPlayHLSArgs{in: "movie.mkv", seek: 30, pace: true, d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1"}},
			want: [][]string{{"-ss", "30", "-readrate", "4", "-readrate_initial_burst", "30", "-i", "movie.mkv"}},
		},
		{
			// FFmpeg 8 otherwise reads the burst at 4.2x: seek restarts wait.
			name: "paced copy bursts at once where FFmpeg has a catch-up rate",
			args: airPlayHLSArgs{in: "movie.mkv", pace: true, catchup: true, d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1"}},
			want: [][]string{{"-readrate", "4", "-readrate_initial_burst", "30", "-readrate_catchup", "1000", "-i", "movie.mkv"}},
		},
		{
			// Unpaced, macOS stops loading the finished media playlist.
			name: "hdr transcode is paced like a copy",
			args: airPlayHLSArgs{in: "movie.mkv", pace: true, d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "hvc1", HDR: "smpte2084"}},
			plan: airPlayHDREncoderCandidates("linux")[0],
			want: [][]string{{"-readrate", "4", "-readrate_initial_burst", "30", "-i", "movie.mkv"}},
		},
		{
			name:   "sdr transcode is never paced",
			args:   airPlayHLSArgs{pace: true, d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1"}},
			plan:   software,
			absent: []string{"-readrate", "-readrate_initial_burst"},
		},
		{
			name: "interlaced software transcode deinterlaces before subtitles",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", Deinterlace: true, Burn: true}, deint: deint, burn: &subtitleBurn{filter: "subtitles='movie.srt'", cleanup: func() {}}},
			plan: software,
			want: [][]string{{"-vf", joinVideoFilters(deint, "subtitles='movie.srt'", softwareTranscodeScaleFilter, "format=yuv420p")}},
		},
		{
			name: "interlaced cuda transcode deinterlaces on the gpu",
			args: airPlayHLSArgs{d: interlaced, deint: deint},
			plan: software,
			hw:   "cuda",
			want: [][]string{{"-vf", cudaDeinterlaceFilter + "," + cudaTranscodeScaleFilter}},
		},
		{
			name: "interlaced vaapi transcode deinterlaces on the gpu",
			args: airPlayHLSArgs{d: interlaced, deint: deint},
			plan: software,
			hw:   "vaapi",
			want: [][]string{{"-vf", vaapiDeinterlaceFilter + "," + vaapiTranscodeScaleFilter}},
		},
		{
			name: "interlaced bitmap burn deinterlaces before the overlay",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", Deinterlace: true, Burn: true}, deint: deint, burn: &subtitleBurn{bitmap: &EmbeddedSubtitle{Track: 0, Bitmap: true}, cleanup: func() {}}},
			plan: software,
			want: [][]string{{"-filter_complex", "[0:v:0]" + deint + "[pre];[0:s:0][pre]scale2ref[sub][video];[video][sub]overlay=eof_action=pass," + softwareTranscodeScaleFilter + ",format=yuv420p[out]"}},
		},
		{
			name: "dts surround converts to eac3",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1", AudioCodec: "eac3", AudioChannels: 6}, track: 1},
			want: [][]string{{"-map", "0:a:0"}, {"-c:a", "eac3", "-b:a", "640k", "-ar", "48000", "-ac", "6"}},
		},
		{
			name: "opus converts to aac stereo",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1", AudioCodec: "aac", AudioChannels: 2}},
			want: [][]string{{"-c:a", "aac", "-b:a", "192k", "-ar", "48000", "-ac", "2"}},
		},
		{
			name: "silent video drops audio",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1"}},
			want: [][]string{{"-an"}},
			absent: []string{
				"0:a:0?",
			},
		},
		{
			name: "transcode forces 2s keyframes",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", AudioCopy: true, AudioCodec: "aac"}},
			plan: software,
			want: [][]string{
				{"-vf", joinVideoFilters(softwareTranscodeScaleFilter, "format=yuv420p")},
				{"-c:v", "libx264", "-profile:v", "high", "-level", "4.1"},
				{"-sc_threshold", "0"},
				{"-force_key_frames", "expr:gte(t,n_forced*2)"},
			},
		},
		{
			name: "hdr transcode encodes HEVC Main 10 keeping PQ, decoded to system memory",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "hvc1", HDR: "smpte2084", AudioCodec: "aac"}},
			plan: airPlayHDREncoderCandidates("linux")[0],
			hw:   cudaDownloadDecoder,
			want: [][]string{
				{"-hwaccel", "cuda", "-i", "movie.mkv"},
				{"-vf", joinVideoFilters(softwareTranscodeScaleFilter, "format=p010le")},
				{"-c:v", "hevc_nvenc", "-profile:v", "main10"},
				{"-force_key_frames", "expr:gte(t,n_forced*2)"},
				{"-tag:v", "hvc1", "-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc"},
			},
			absent: []string{"-hwaccel_output_format"},
		},
		{
			name: "tone-map runs after downscaling, burned text after it",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", ToneMap: true, Burn: true, AudioCodec: "aac"},
				toneMap: airPlayToneMapFilter, burn: &subtitleBurn{filter: "subtitles='movie.srt'", cleanup: func() {}}},
			plan: software,
			want: [][]string{{"-vf", joinVideoFilters(softwareTranscodeScaleFilter, airPlayToneMapFilter, "subtitles='movie.srt'", "format=yuv420p")}},
			// HDR signaling would stall the receiver on SDR H.264.
			absent: []string{"-color_trc", "-tag:v"},
		},
		{
			// Float RGB at 4K runs below realtime: scale, then tone-map.
			name: "bitmap overlay tone-maps at 1080p, before the overlay",
			args: airPlayHLSArgs{d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", ToneMap: true, Burn: true}, toneMap: airPlayToneMapFilter,
				burn: &subtitleBurn{bitmap: &EmbeddedSubtitle{Track: 0, Bitmap: true}, cleanup: func() {}}},
			plan: software,
			want: [][]string{{"-filter_complex", "[0:v:0]" + softwareTranscodeScaleFilter + "," + airPlayToneMapFilter + "[pre];[0:s:0][pre]scale2ref[sub][video];[video][sub]overlay=eof_action=pass,format=yuv420p[out]"}},
		},
		{
			// A -copyts offset would become an initial empty edit in fMP4.
			name:   "seek restarts the output at zero",
			args:   airPlayHLSArgs{in: "movie.mkv", seek: 30, d: AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1", AudioCopy: true, AudioCodec: "aac"}},
			want:   [][]string{{"-ss", "30", "-i", "movie.mkv"}},
			absent: []string{"-copyts", "-output_ts_offset"},
		},
		{
			name: "burn-in filters in source time, output from zero",
			args: airPlayHLSArgs{in: "movie.mkv", seek: 30, d: AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", Burn: true, AudioCodec: "aac"}, burn: &subtitleBurn{filter: "subtitles='movie.srt'", outputSeek: 30, cleanup: func() {}}},
			plan: software,
			want: [][]string{
				{"-ss", "30", "-i", "movie.mkv"},
				{"-vf", joinVideoFilters("setpts=PTS+(30)/TB", "subtitles='movie.srt'", "setpts=PTS-(30)/TB", softwareTranscodeScaleFilter, "format=yuv420p")},
			},
			absent: []string{"-copyts", "-output_ts_offset"},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			tc.args.ffmpeg = "ffmpeg"
			if tc.args.in == "" {
				tc.args.in = "movie.mkv"
			}
			args := tc.args.build(tc.plan, tc.hw)
			for _, seq := range tc.want {
				if !argsHave(args, seq...) {
					t.Fatalf("args lack %q:\n%q", seq, args)
				}
			}
			for _, arg := range tc.absent {
				if slices.Contains(args, arg) {
					t.Fatalf("args must not contain %q:\n%q", arg, args)
				}
			}
		})
	}
}

func TestStartAirPlayHLSKeepsForeignDirectory(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := StartAirPlayHLS(t.Context(), "movie.mkv", &TranscodeOptions{FFmpegPath: "ffmpeg"}, AirPlayDecision{Mode: AirPlayRemux}, dir)
	if !errors.Is(err, ErrHLSDirNotEmpty) {
		t.Fatalf("StartAirPlayHLS error = %v, want ErrHLSDirNotEmpty", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("existing file was touched: %v", err)
	}
}

func requireFFmpegTools(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := ResolveFFprobePath(ffmpeg); err != nil {
		t.Skip("ffprobe not installed")
	}
	return ffmpeg
}

// makeHLSSource renders 10s of H.264 (keyframe every 2s) + Opus into MKV.
func makeHLSSource(t *testing.T, ffmpeg string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.mkv")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=10",
		"-f", "lavfi", "-i", "sine=f=440:d=10",
		"-c:v", "libx264", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-c:a", "libopus", "-shortest", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot render test media (libx264/libopus?): %v: %s", err, out)
	}
	return path
}

func TestStartAirPlayHLSWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := makeHLSSource(t, ffmpeg)
	subs := filepath.Join(t.TempDir(), "source.srt")
	srt := "1\n00:00:01,000 --> 00:00:02,000\nEarly\n\n2\n00:00:07,000 --> 00:00:08,000\nLate\n"
	if err := os.WriteFile(subs, []byte(srt), 0o644); err != nil {
		t.Fatal(err)
	}
	streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	tt := []struct {
		name      string
		subtitle  bool
		force     bool
		seek      int
		mode      AirPlayMode
		origin    [2]float64
		vttHas    []string
		vttLacks  []string
		segments6 bool
		relative  bool
	}{
		{name: "remux with WebVTT", subtitle: true, mode: AirPlayRemux, origin: [2]float64{0, 0.1}, vttHas: []string{"00:00:01.000 --> 00:00:02.000", "Early", "Late"}},
		// FFmpeg runs in the job dir: CLI paths are relative to the user's.
		{name: "relative source and subtitles", subtitle: true, relative: true, mode: AirPlayRemux, origin: [2]float64{0, 0.1}, vttHas: []string{"Early", "Late"}},
		// Copy seeks start at the previous keyframe (4s) and say so.
		{name: "remux seek starts at keyframe", subtitle: true, seek: 5, mode: AirPlayRemux, origin: [2]float64{3.8, 4.1}, vttHas: []string{"Late"}, vttLacks: []string{"Early"}},
		{name: "transcode", force: true, mode: AirPlayTranscode, origin: [2]float64{0, 0.1}, segments6: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			need := AirPlaySubtitleNone
			src := source
			opts := &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek}
			if tc.subtitle {
				need = AirPlaySubtitleText
				opts.SubsPath = subs
			}
			if tc.relative {
				t.Chdir(filepath.Dir(source))
				src = filepath.Base(source)
				rel, err := filepath.Rel(filepath.Dir(source), subs)
				if err != nil {
					t.Fatal(err)
				}
				opts.SubsPath = rel
			}
			d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: "mkv", Subtitle: need, ForceTranscode: tc.force})
			if d.Mode != tc.mode {
				t.Fatalf("decision = %s (%s), want %s", d.Mode, d.Reason, tc.mode)
			}
			// % is an FFmpeg segment template character (%d = number).
			dir := filepath.Join(t.TempDir(), "job 100%d")
			job, err := StartAirPlayHLS(t.Context(), src, opts, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := job.Ready(ctx); err != nil {
				t.Fatalf("Ready: %v", err)
			}
			if origin := job.Origin(); origin < tc.origin[0] || origin > tc.origin[1] {
				t.Fatalf("Origin = %v, want within %v", origin, tc.origin)
			}
			master, err := os.ReadFile(filepath.Join(dir, hlsMasterName))
			if err != nil {
				t.Fatalf("read master: %v", err)
			}
			for _, want := range []string{`CODECS="avc1.`, ",mp4a.40.2", "RESOLUTION=320x240", "stream.m3u8"} {
				if !strings.Contains(string(master), want) {
					t.Fatalf("master lacks %q:\n%s", want, master)
				}
			}
			if got := strings.Contains(string(master), `SUBTITLES="subs"`); got != tc.subtitle || job.Subtitles() != tc.subtitle {
				t.Fatalf("subtitle rendition = %v/%v, want %v:\n%s", got, job.Subtitles(), tc.subtitle, master)
			}
			if tc.subtitle {
				vtt, err := os.ReadFile(filepath.Join(dir, hlsSubsVTT))
				if err != nil {
					t.Fatalf("read subs.vtt: %v", err)
				}
				if !strings.HasPrefix(string(vtt), "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:") {
					t.Fatalf("subs.vtt lacks X-TIMESTAMP-MAP:\n%s", vtt)
				}
				for _, want := range tc.vttHas {
					if !strings.Contains(string(vtt), want) {
						t.Fatalf("subs.vtt lacks %q:\n%s", want, vtt)
					}
				}
				for _, gone := range tc.vttLacks {
					if strings.Contains(string(vtt), gone) {
						t.Fatalf("subs.vtt keeps %q from before the output start:\n%s", gone, vtt)
					}
				}
			}

			select {
			case <-job.Done():
			case <-ctx.Done():
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil || !job.Complete() {
				t.Fatalf("finished job: err %v, complete %v", err, job.Complete())
			}
			playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
			if err != nil || len(playlist.segments) == 0 || !playlist.endList {
				t.Fatalf("media playlist: %+v, %v", playlist, err)
			}
			if tc.segments6 {
				for _, seg := range playlist.segments[:len(playlist.segments)-1] {
					if seg.duration < 5.9 || seg.duration > 6.1 {
						t.Fatalf("transcoded segments must be cut at forced keyframes: %+v", playlist.segments)
					}
				}
			}
			if err := job.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("Close left %s: %v", dir, err)
			}
		})
	}
}

// renderTestMedia runs FFmpeg with args and an output path in a temp dir.
func renderTestMedia(t *testing.T, ffmpeg, name string, args ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	args = append([]string{"-hide_banner", "-loglevel", "error"}, append(args, path)...)
	if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Skipf("cannot render test media: %v: %s", err, out)
	}
	return path
}

// injectDolbyVision5 marks the only hvc1 track of a moov-last MP4 as Dolby
// Vision profile 5 (dvcC after hvcC, level 1), as WEB-DL files carry it.
func injectDolbyVision5(t *testing.T, data []byte) []byte {
	t.Helper()
	path := []string{"moov", "trak", "mdia", "minf", "stbl", "stsd", "hvc1"}
	// Bytes before the child boxes: stsd version/flags + entry count, and
	// the visual sample entry fields.
	skip := map[string]int{"stsd": 8, "hvc1": visualSampleEntrySize}
	var offsets []int
	start, end := 0, len(data)
	mdat := -1
	for _, name := range path {
		found := false
		for off := start; off+8 <= end; {
			size := int(binary.BigEndian.Uint32(data[off:]))
			if size < 8 || off+size > end {
				t.Fatalf("bad %q box at %d", data[off+4:off+8], off)
			}
			typ := string(data[off+4 : off+8])
			if typ == "mdat" {
				mdat = off
			}
			if typ == name {
				offsets = append(offsets, off)
				start, end, found = off+8+skip[name], off+size, true
				break
			}
			off += size
		}
		if !found {
			t.Fatalf("no %s box", name)
		}
	}
	if mdat < 0 || mdat > offsets[0] {
		t.Fatal("moov must follow mdat: growing it would move the samples")
	}
	dvcC := []byte{0, 0, 0, 32, 'd', 'v', 'c', 'C', 1, 0, 5 << 1, 1<<3 | 0x5}
	dvcC = append(dvcC, make([]byte, 20)...)
	out := slices.Concat(data[:end], dvcC, data[end:])
	for _, off := range offsets {
		binary.BigEndian.PutUint32(out[off:], binary.BigEndian.Uint32(out[off:])+uint32(len(dvcC)))
	}
	return out
}

// Real-world sources the MKV+Opus test does not reach: each must play to
// the end with the codec string the receiver needs.
func TestStartAirPlayHLSSourcesWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	lavfi := []string{"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=4", "-f", "lavfi", "-i", "sine=f=440:d=4"}
	tt := []struct {
		name   string
		ext    string
		source func(t *testing.T) string
		mode   AirPlayMode
		deint  bool
		codecs []string
		seek   int
		// dolbyVision needs FFmpeg 6.1 to write dvh1 and dvcC into HLS.
		dolbyVision bool
	}{
		{
			name: "mpeg-ts h264 aac copies adts audio",
			ext:  "ts",
			source: func(t *testing.T) string {
				return renderTestMedia(t, ffmpeg, "source.ts", append(lavfi, "-c:v", "libx264", "-g", "50", "-c:a", "aac", "-shortest")...)
			},
			mode:   AirPlayRemux,
			codecs: []string{`CODECS="avc1.`, ",mp4a.40.2"},
		},
		{
			name: "interlaced mpeg-ts deinterlaces and copies adts audio",
			ext:  "ts",
			source: func(t *testing.T) string {
				return renderTestMedia(t, ffmpeg, "source.ts", append(lavfi, "-c:v", "libx264", "-flags", "+ildct+ilme", "-top", "1", "-g", "50", "-c:a", "aac", "-shortest")...)
			},
			mode:   AirPlayTranscode,
			deint:  true,
			codecs: []string{`CODECS="avc1.`, ",mp4a.40.2"},
		},
		{
			name: "avi with b-frames transcodes from the seek",
			ext:  "avi",
			source: func(t *testing.T) string {
				return renderTestMedia(t, ffmpeg, "source.avi", append(lavfi, "-c:v", "libx264", "-bf", "2", "-g", "50", "-c:a", "ac3", "-shortest")...)
			},
			mode:   AirPlayTranscode,
			codecs: []string{`CODECS="avc1.`, ",ac-3"},
			seek:   1,
		},
		{
			name: "avi without b-frames remuxes",
			ext:  "avi",
			source: func(t *testing.T) string {
				return renderTestMedia(t, ffmpeg, "source.avi", append(lavfi, "-c:v", "libx264", "-bf", "0", "-g", "50", "-c:a", "ac3", "-shortest")...)
			},
			mode:   AirPlayRemux,
			codecs: []string{`CODECS="avc1.`, ",ac-3"},
		},
		{
			name: "dolby vision 5 mkv keeps its dvcC",
			ext:  "mkv",
			source: func(t *testing.T) string {
				hevc := renderTestMedia(t, ffmpeg, "hevc.mp4", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=2",
					"-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error", "-tag:v", "hvc1")
				data, err := os.ReadFile(hevc)
				if err != nil {
					t.Fatal(err)
				}
				dv := filepath.Join(t.TempDir(), "dv.mp4")
				if err := os.WriteFile(dv, injectDolbyVision5(t, data), 0o644); err != nil {
					t.Fatal(err)
				}
				return renderTestMedia(t, ffmpeg, "source.mkv", "-i", dv, "-c", "copy")
			},
			mode:        AirPlayRemux,
			codecs:      []string{`CODECS="dvh1.05.01"`},
			dolbyVision: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dolbyVision && !FFmpegAtLeast(t.Context(), ffmpeg, 6, 1) {
				t.Skip("FFmpeg before 6.1 drops Dolby Vision from HLS; airplaymedia refuses it")
			}
			source := tc.source(t)
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: tc.ext})
			if d.Mode != tc.mode || d.Deinterlace != tc.deint {
				t.Fatalf("decision = %s deinterlace %v (%s), want %s %v", d.Mode, d.Deinterlace, d.Reason, tc.mode, tc.deint)
			}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), source, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek}, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := job.Ready(ctx); err != nil {
				t.Fatalf("Ready: %v", err)
			}
			select {
			case <-job.Done():
			case <-ctx.Done():
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil || !job.Complete() {
				t.Fatalf("finished job: err %v, complete %v", err, job.Complete())
			}
			playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
			if err != nil {
				t.Fatalf("read playlist: %v", err)
			}
			if want := streams.Duration - float64(tc.seek); math.Abs(playlist.duration()-want) > 0.2 {
				t.Fatalf("playlist duration = %.2f, want %.2f", playlist.duration(), want)
			}
			master, err := os.ReadFile(filepath.Join(dir, hlsMasterName))
			if err != nil {
				t.Fatalf("read master: %v", err)
			}
			for _, want := range tc.codecs {
				if !strings.Contains(string(master), want) {
					t.Fatalf("master lacks %q:\n%s", want, master)
				}
			}
		})
	}
}

// AVI has no presentation times, so FFmpeg shows its B-frame video late:
// picture and sound must still play together, also after a seek.
func TestStartAirPlayHLSKeepsAVIInSyncWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	tt := []struct {
		name  string
		codec []string
		seek  int
	}{
		{name: "h264", codec: syncClipH264},
		{name: "h264 from a seek", codec: syncClipH264, seek: 2},
		{name: "mpeg4", codec: syncClipMPEG4},
		{name: "mpeg4 from a seek", codec: syncClipMPEG4, seek: 2},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			source := renderSyncClip(t, ffmpeg, "source.avi", tc.codec...)
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: "avi"})
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), source, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek}, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			select {
			case <-job.Done():
			case <-time.After(time.Minute):
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil {
				t.Fatalf("job: %v", err)
			}
			requireInSync(t, ffmpeg, filepath.Join(dir, hlsStreamName))
		})
	}
}

// B-frames that only start later in an AVI must still play in order and with
// their sound, copied or transcoded, whatever FFmpeg can do.
func TestStartAirPlayHLSOrdersLateBFramesWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := renderLateBFrames(t, ffmpeg, syncClipH264...)
	tt := []struct {
		name      string
		transcode bool
		seek      int
		// old hides what FFmpeg before 6.0 lacks; open reads an open file,
		// as the Web UI does.
		old, open bool
	}{
		{name: "copy"},
		{name: "copy from a seek before the b-frames", seek: 5},
		{name: "copy from a seek among the b-frames", seek: 10},
		{name: "transcode", transcode: true},
		{name: "transcode from a seek before the b-frames", transcode: true, seek: 5},
		{name: "transcode from a seek among the b-frames", transcode: true, seek: 10},
		{name: "old ffmpeg", old: true},
		{name: "old ffmpeg from a seek", old: true, seek: 5},
		{name: "old ffmpeg open file", old: true, open: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := ffmpeg
			if tc.old {
				ffmpeg = oldFFmpeg(t, ffmpeg)
			}
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			var input any = source
			if tc.open {
				f, err := os.Open(source)
				if err != nil {
					t.Fatal(err)
				}
				input = f // closed by the job
			}
			in := AirPlayDecisionInput{Streams: streams, Ext: "avi", ForceTranscode: tc.transcode}
			d := AirPlayCheckCopy(t.Context(), ffmpeg, input, in, AirPlayDecide(in))
			// Only FFmpeg 6.0+ can time a copy.
			wantTranscode := tc.transcode || !ffmpegBSFAvailable(ffmpeg, "dts2pts")
			if transcode := d.Mode == AirPlayTranscode; transcode != wantTranscode {
				t.Fatalf("decision = %s (%s), want transcode %v", d.Mode, d.Reason, wantTranscode)
			}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), input, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek}, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			select {
			case <-job.Done():
			case <-time.After(time.Minute):
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil {
				t.Fatalf("job: %v", err)
			}
			output := filepath.Join(dir, hlsStreamName)
			requireEvenFrames(t, ffmpeg, output, 25)
			requireInSync(t, ffmpeg, output)
		})
	}
}

// The receiver starts at the target of a seek, so the output must begin there,
// also for open files (Web UI) with FFmpeg before 6.0. A stream it cannot seek
// must fail rather than play from the beginning.
func TestStartAirPlayHLSSeeksReadersWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := makeHLSSource(t, ffmpeg)
	const seek, duration = 7, 10.0
	tt := []struct {
		name    string
		old     bool
		input   func(*os.File) any
		wantErr error
	}{
		{name: "open file with old ffmpeg", old: true, input: func(f *os.File) any { return f }},
		{name: "plain reader", input: func(f *os.File) any { return struct{ io.ReadCloser }{f} }, wantErr: ErrHLSSeek},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := ffmpeg
			if tc.old {
				ffmpeg = oldFFmpeg(t, ffmpeg)
			}
			f, err := os.Open(source)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			d := AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", AudioCodec: "aac"}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), tc.input(f), &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: seek}, d, dir)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("StartAirPlayHLS error = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = job.Close() })
			select {
			case <-job.Done():
			case <-time.After(time.Minute):
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil {
				t.Fatalf("job: %v", err)
			}
			playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
			if err != nil {
				t.Fatal(err)
			}
			if got := playlist.duration(); job.Origin() != seek || math.Abs(got-(duration-seek)) > 0.3 {
				t.Fatalf("%vs of output from %v, want %vs from %v", got, job.Origin(), duration-seek, seek)
			}
		})
	}
}

// oldFFmpeg wraps ffmpeg without the bitstream filters and the fd: protocol
// that FFmpeg before 6.0 lacks.
func oldFFmpeg(t *testing.T, ffmpeg string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("wrapper needs a shell")
	}
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n*-bsfs*|*-protocols*) exit 0 ;;\nesac\nexec '" + ffmpeg + "' \"$@\"\n"
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ffprobe, filepath.Join(dir, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	return path
}

// HDR output must reach the receiver as the media playlist with its PQ
// signaling intact; SDR output as the master, with no HDR tags left.
func TestStartAirPlayHLSHDRWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := renderTestMedia(t, ffmpeg, "hdr10.mkv",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=4", "-f", "lavfi", "-i", "sine=f=440:d=4",
		"-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error:hdr10=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", "-c:a", "ac3", "-shortest")
	streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !streams.Video.HDR() {
		t.Fatalf("source not probed as HDR: %+v", *streams.Video)
	}
	hdrEncoder := AirPlayHDREncoderAvailable(ffmpeg)
	tt := []struct {
		name string
		in   AirPlayDecisionInput
		// brokenHDR makes the HDR encoder fail to start; pipe feeds a
		// reader FFmpeg cannot seek; trcOnly tags only the PQ transfer.
		brokenHDR, pipe, trcOnly bool
		needEncoder              bool
		playlist                 string
		codec                    string
		transfer                 string
	}{
		{name: "remux keeps HDR", playlist: "stream.m3u8", codec: "hevc", transfer: "smpte2084"},
		{name: "transcode without HDR encoder tone-maps", in: AirPlayDecisionInput{ForceTranscode: true}, playlist: "master.m3u8", codec: "h264", transfer: "bt709"},
		{name: "transcode keeps HDR on HEVC Main 10", in: AirPlayDecisionInput{ForceTranscode: true, HDREncoder: true}, needEncoder: true,
			playlist: "stream.m3u8", codec: "hevc", transfer: "smpte2084"},
		{name: "failed HDR encoder falls back to tone-mapped SDR", in: AirPlayDecisionInput{ForceTranscode: true, HDREncoder: true}, brokenHDR: true,
			playlist: "master.m3u8", codec: "h264", transfer: "bt709"},
		// A pipe cannot replay a failed HDR encode as SDR.
		{name: "pipe input transcode tone-maps", in: AirPlayDecisionInput{ForceTranscode: true, HDREncoder: true}, pipe: true,
			playlist: "master.m3u8", codec: "h264", transfer: "bt709"},
		// zscale finds no path from unknown primaries.
		{name: "HDR without primaries tag tone-maps", in: AirPlayDecisionInput{ForceTranscode: true}, trcOnly: true,
			playlist: "master.m3u8", codec: "h264", transfer: "bt709"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needEncoder && !hdrEncoder {
				t.Skip("no hardware HEVC Main 10 encoder")
			}
			if tc.brokenHDR {
				key := transcodeEncoderCacheKey(ffmpeg, videoEncoderProfileAirPlayHDR)
				old, had := transcodeVideoEncoderCache.Load(key)
				transcodeVideoEncoderCache.Store(key, videoEncoderPlan{codec: "hevc_nvenc", hardware: true, codecArgs: []string{"-c:v", "no_such_encoder"}})
				t.Cleanup(func() {
					transcodeVideoEncoderCache.Delete(key)
					if had {
						transcodeVideoEncoderCache.Store(key, old)
					}
				})
			}
			source, streams := source, streams
			if tc.trcOnly {
				source = renderTestMedia(t, ffmpeg, "pq-only.mkv", "-f", "lavfi", "-i", "testsrc2=s=320x240:r=25:d=4",
					"-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error:transfer=smpte2084", "-color_trc", "smpte2084")
				var err error
				if streams, err = GetMediaStreamsContext(t.Context(), ffmpeg, source); err != nil || !streams.Video.HDR() {
					t.Fatalf("PQ-only source probed %+v, %v", streams.Video, err)
				}
			}
			in := tc.in
			in.Streams, in.Ext = streams, "mkv"
			d := AirPlayDecide(in)
			dir := filepath.Join(t.TempDir(), "job")
			var input any = source
			if tc.pipe {
				f, err := os.Open(source)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = f.Close() })
				input = io.MultiReader(f)
			}
			job, err := StartAirPlayHLS(t.Context(), input, &TranscodeOptions{FFmpegPath: ffmpeg}, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := job.Ready(ctx); err != nil {
				t.Fatalf("Ready: %v", err)
			}
			if got := job.Playlist(); got != tc.playlist {
				t.Fatalf("Playlist = %q, want %q (%s)", got, tc.playlist, d.Reason)
			}
			out := firstHLSFragment(t, dir)
			got, err := GetMediaStreamsContext(t.Context(), ffmpeg, out)
			if err != nil {
				t.Fatalf("probe output: %v", err)
			}
			v := got.Video
			if v.Codec != tc.codec || v.ColorTransfer != tc.transfer {
				t.Fatalf("output %s %s, want %s %s", v.Codec, v.ColorTransfer, tc.codec, tc.transfer)
			}
			if tc.codec == "hevc" && (v.Tag != "hvc1" || v.BitDepth != 10) {
				t.Fatalf("HDR output tag %q depth %d, want hvc1 10-bit", v.Tag, v.BitDepth)
			}
		})
	}
}

// Looking for the keyframe before a seek must not hold up the start on a link
// or torrent too slow for it.
func TestStartAirPlayHLSSlowLinkSkipsKeyframeSearch(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	source := renderTestMedia(t, ffmpeg, "movie.ts", "-f", "lavfi", "-i", "testsrc=s=160x96:r=24:d=10", "-c:v", "mpeg2video", "-g", "240")
	// Burning needs a software decoder, which leaves the search the first to read.
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:06,000 --> 00:00:08,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-r.Context().Done() // the search gets no data
			return
		}
		http.ServeFile(w, r, source)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	d := AirPlayDecision{Mode: AirPlayTranscode, VideoTag: "avc1", FindKeyframe: true, Burn: true}
	job, err := StartAirPlayHLS(ctx, server.URL+"/movie.ts", &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: 5, SubsPath: subs}, d, filepath.Join(t.TempDir(), "job"))
	if err != nil {
		t.Fatalf("StartAirPlayHLS: %v", err)
	}
	t.Cleanup(func() { _ = job.Close() })
	if err := job.Ready(ctx); err != nil {
		t.Fatalf("not ready: %v", err)
	}
	if requests.Load() < 2 {
		t.Fatal("the source was not searched")
	}
}

// An open-GOP HEVC segment starts at a CRA followed by leading pictures
// that present before it. FFmpeg's DASH sidx fixup moved the CRA onto the
// first leading picture's time: frames out of order at every segment.
func TestStartAirPlayHLSOpenGOPKeepsFrameTimes(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	if hlsSegmentOptionsFlag(ffmpeg) == "" {
		t.Skip("FFmpeg cannot pass fMP4 segment options")
	}
	source := renderTestMedia(t, ffmpeg, "open-gop.mkv", "-f", "lavfi", "-i", "testsrc2=s=160x96:r=25:d=14",
		"-c:v", "libx265", "-x265-params", "log-level=error:keyint=50:min-keyint=50:scenecut=0:open-gop=1:bframes=4")
	streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: "mkv"})
	if d.Mode != AirPlayRemux {
		t.Fatalf("decision = %s (%s), want remux", d.Mode, d.Reason)
	}
	dir := filepath.Join(t.TempDir(), "job")
	job, err := StartAirPlayHLS(t.Context(), source, &TranscodeOptions{FFmpegPath: ffmpeg}, d, dir)
	if err != nil {
		t.Fatalf("StartAirPlayHLS: %v", err)
	}
	t.Cleanup(func() { _ = job.Close() })
	select {
	case <-job.Done():
	case <-time.After(time.Minute):
		t.Fatal("job did not finish")
	}
	if !job.Complete() {
		t.Fatalf("job incomplete: %v", job.Err())
	}

	playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
	if err != nil || len(playlist.segments) < 2 {
		t.Fatalf("media playlist: %v, %d segments, want 2+", err, len(playlist.segments))
	}
	var data []byte
	names := []string{hlsInitName}
	for _, s := range playlist.segments {
		names = append(names, s.uri)
	}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	joined := filepath.Join(t.TempDir(), "all.mp4")
	if err := os.WriteFile(joined, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ffprobe, _ := ResolveFFprobePath(ffmpeg)
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts", "-of", "csv=p=0", joined).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	pts := strings.Fields(string(out))
	slices.Sort(pts)
	if dup := len(pts) - len(slices.Compact(slices.Clone(pts))); dup > 0 {
		t.Fatalf("%d of %d frames share a presentation time", dup, len(pts))
	}
}

// Seeking a video that needs re-encoding while its audio is copied must not
// play the audio since the last keyframe over a missing picture, nor freeze on
// the next keyframe where the demuxer lands between two (MPEG-TS).
func TestStartAirPlayHLSTranscodeSeekStartsTogether(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:18,000 --> 00:00:20,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tt := []struct {
		name, ext string
		burn      bool
	}{
		{name: "mkv", ext: "mkv"},
		{name: "mkv burned subtitles", ext: "mkv", burn: true},
		{name: "ts", ext: "ts"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			source := sparseKeyframeMedia(t, ffmpeg, "sparse."+tc.ext)
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			in := AirPlayDecisionInput{Streams: streams, Ext: tc.ext, Subtitle: AirPlaySubtitleNone}
			opts := &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: 17}
			if tc.burn {
				in.Subtitle, in.Burn, opts.SubsPath = AirPlaySubtitleText, true, subs
			}
			d := AirPlayDecide(in)
			if d.Mode != AirPlayTranscode || !d.AudioCopy {
				t.Fatalf("decision = %+v, want transcoded video with copied audio", d)
			}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), source, opts, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := job.Ready(ctx); err != nil {
				t.Fatalf("Ready: %v", err)
			}
			first := firstHLSFragment(t, dir)
			for _, stream := range []string{"v:0", "a:0"} {
				if pts := firstPTS(t, ffprobe, stream, first); pts > 0.5 {
					t.Fatalf("%s starts at %v, want within 0.5s", stream, pts)
				}
			}
			requireSparseSeekStart(t, ffmpeg, first)
		})
	}
}

// sparseSeek is the second to seek sparseKeyframeMedia to.
const sparseSeek = 17

// sparseKeyframeMedia has a keyframe every 10s. At sparseSeek the tone turns
// from 1 to 3 kHz and the picture is white for a second.
func sparseKeyframeMedia(t *testing.T, ffmpeg, name string, args ...string) string {
	t.Helper()
	return renderTestMedia(t, ffmpeg, name, append([]string{
		"-f", "lavfi", "-i", "color=black:s=160x96:r=24:d=26,geq=lum='if(between(T,17,18),235,16)'",
		"-f", "lavfi", "-i", "aevalsrc='sin(2*PI*if(lt(t,17),1000,3000)*t)':d=26:s=48000",
		"-c:v", "mpeg2video", "-g", "240", "-sc_threshold", "1000000000", "-c:a", "aac",
	}, args...)...)
}

// requireSparseSeekStart checks that picture and sound of media, a transcode
// of sparseKeyframeMedia from sparseSeek, are those of the seek.
func requireSparseSeekStart(t *testing.T, ffmpeg, media string) {
	t.Helper()
	pcm, err := exec.Command(ffmpeg, "-loglevel", "error", "-ss", "0.5", "-i", media, "-map", "0:a", "-t", "1", "-ac", "1", "-ar", "48000", "-f", "s16le", "-").Output()
	if err != nil {
		t.Fatalf("decode audio: %v", err)
	}
	crossings := 0
	for i := 2; i+1 < len(pcm); i += 2 {
		if (pcm[i+1]^pcm[i-1])&0x80 != 0 {
			crossings++
		}
	}
	if hz := crossings / 2; hz < 2700 {
		t.Fatalf("audio is a %d Hz tone, want 3000: it is from before the seek", hz)
	}
	requireSparsePicture(t, ffmpeg, media, sparseSeek, sparseSeek+0.2, sparseSeek+0.8, sparseSeek+1.2)
}

// requireSparsePicture checks the picture at source seconds of media, a
// transcode of sparseKeyframeMedia from second start.
func requireSparsePicture(t *testing.T, ffmpeg, media string, start float64, seconds ...float64) {
	t.Helper()
	for _, at := range seconds {
		frame, err := exec.Command(ffmpeg, "-loglevel", "error", "-i", media, "-ss", strconv.FormatFloat(at-start, 'f', 3, 64),
			"-frames:v", "1", "-vf", "scale=1:1", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
		if err != nil || len(frame) != 1 {
			t.Fatalf("decode frame at %vs: %v", at, err)
		}
		if white, want := frame[0] > 128, at >= sparseSeek && at < sparseSeek+1; white != want {
			t.Fatalf("picture at %vs: white = %v, want %v", at, white, want)
		}
	}
}

// firstPTS is when stream starts in media, in seconds.
func firstPTS(t *testing.T, ffprobe, stream, media string) float64 {
	t.Helper()
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", stream, "-show_entries", "packet=pts_time", "-of", "csv=p=0", media).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	pts, err := strconv.ParseFloat(strings.Trim(line, ", \r"), 64)
	if err != nil {
		t.Fatalf("no first %s packet: %q", stream, line)
	}
	return pts
}

// After a seek picture and sound must start together at the reported
// position, with WebVTT cues matching it, also where the demuxer does not
// land on a keyframe (MPEG-TS) or the audio is re-encoded beside copied
// video.
func TestStartAirPlayHLSRemuxSeekStartsTogether(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:22,000 --> 00:00:22,500\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const duration = 26.0
	tt := []struct {
		name, ext string
		audio     string // "" for none
		start     string // container start time
		gop       string // frames at 25 fps
		seek      int
		copied    bool // the audio needs no re-encoding
		origin    float64
	}{
		{name: "ts sparse keyframes", ext: "ts", audio: "aac", start: "0", gop: "250", seek: 17, copied: true, origin: 10},
		{name: "ts starting at 100s", ext: "ts", audio: "aac", start: "100", gop: "250", seek: 17, copied: true, origin: 10},
		{name: "ts converted audio", ext: "ts", audio: "mp2", start: "100", gop: "250", seek: 17, origin: 10},
		{name: "ts without audio", ext: "ts", start: "0", gop: "250", seek: 17, origin: 10},
		{name: "ts before the second keyframe", ext: "ts", audio: "aac", start: "0", gop: "250", seek: 5, copied: true, origin: 0},
		{name: "ts past the last keyframe", ext: "ts", audio: "aac", start: "0", gop: "250", seek: 21, copied: true, origin: 20},
		{name: "ts dense keyframes", ext: "ts", audio: "aac", start: "0", gop: "25", seek: 17, copied: true, origin: 17},
		{name: "mkv converted audio", ext: "mkv", audio: "mp2", start: "0", gop: "250", seek: 17, origin: 10},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "testsrc=s=160x96:r=25:d=26", "-f", "lavfi", "-i", "sine=d=26:r=48000", "-map", "0:v"}
			if tc.audio != "" {
				args = append(args, "-map", "1:a", "-c:a", tc.audio)
			}
			args = append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", "-bf", "2", "-g", tc.gop, "-keyint_min", tc.gop, "-sc_threshold", "0", "-output_ts_offset", tc.start)
			source := renderTestMedia(t, ffmpeg, "source."+tc.ext, args...)
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: tc.ext, Subtitle: AirPlaySubtitleText})
			if d.Mode != AirPlayRemux || d.AudioCopy != tc.copied {
				t.Fatalf("decision = %+v, want remux with copied audio %v", d, tc.copied)
			}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), source, &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: tc.seek, SubsPath: subs}, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			select {
			case <-job.Done():
			case <-time.After(time.Minute):
				t.Fatal("job did not finish")
			}
			if err := job.Err(); err != nil {
				t.Fatalf("job: %v", err)
			}
			if math.Abs(job.Origin()-tc.origin) > 0.15 {
				t.Fatalf("Origin = %v, want %v", job.Origin(), tc.origin)
			}
			first := firstHLSFragment(t, dir)
			video := firstPTS(t, ffprobe, "v:0", first)
			if video > 0.15 {
				t.Fatalf("picture starts at %v, want at once", video)
			}
			if tc.audio != "" {
				if audio := firstPTS(t, ffprobe, "a:0", first); math.Abs(audio-video) > 0.15 {
					t.Fatalf("sound starts at %v, picture at %v: want together", audio, video)
				}
			}
			// What plays from the origin must be the rest of the source.
			playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
			if err != nil {
				t.Fatal(err)
			}
			if end := job.Origin() + playlist.duration(); math.Abs(end-duration) > 0.3 {
				t.Fatalf("output from %v ends at %v, want %v", job.Origin(), end, duration)
			}
			vtt, err := os.ReadFile(filepath.Join(dir, hlsSubsVTT))
			if err != nil {
				t.Fatal(err)
			}
			if cue := webVTTCueTiming.FindStringSubmatch(string(vtt)); cue == nil || math.Abs(float64(webVTTMilliseconds(cue[1]))/1000-(22-tc.origin)) > 0.15 {
				t.Fatalf("cue at 22s must show %vs into the output:\n%s", 22-tc.origin, vtt)
			}
		})
	}
}

// Burned subtitles after a seek: output starts at 0 with the right captions
// whatever the container's start time, or receivers wait for media that
// never comes.
func TestStartAirPlayHLSBurnSeekIgnoresContainerStart(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	ffprobe, err := ResolveFFprobePath(ffmpeg)
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	if !ffmpegFilterAvailable(ffmpeg, "subtitles") {
		t.Skip("FFmpeg has no subtitles filter")
	}
	subs := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subs, []byte("1\n00:00:09,000 --> 00:00:11,000\nHello there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const seek = 7
	tt := []struct {
		name, ext string
		embedded  string // subtitle codec burned from the container
		gop       string // frames at 25 fps, default 25
	}{
		{name: "ts external", ext: "ts"},
		{name: "ts external sparse keyframes", ext: "ts", gop: "250"},
		{name: "mkv external", ext: "mkv"},
		{name: "mkv embedded srt", ext: "mkv", embedded: "srt"},
		{name: "mkv embedded ass", ext: "mkv", embedded: "ass"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "color=black:s=320x180:r=25:d=14", "-f", "lavfi", "-i", "sine=d=14:r=48000"}
			if tc.embedded != "" {
				args = append(args, "-i", subs, "-map", "2:s", "-c:s", tc.embedded)
			}
			args = append(args, "-map", "0:v", "-map", "1:a", "-c:v", "mpeg2video", "-g", cmp.Or(tc.gop, "25"), "-c:a", "aac", "-output_ts_offset", "100")
			source := renderTestMedia(t, ffmpeg, "source."+tc.ext, args...)
			streams, err := GetMediaStreamsContext(t.Context(), ffmpeg, source)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			opts := &TranscodeOptions{FFmpegPath: ffmpeg, SeekSeconds: seek, SubsPath: subs}
			if tc.embedded != "" {
				opts.SubsPath = ""
				if opts.EmbeddedSubtitle, err = EmbeddedSubtitleForBurn(ffmpeg, source, 0); err != nil || opts.EmbeddedSubtitle == nil {
					t.Fatalf("select embedded subtitle: %v", err)
				}
			}
			d := AirPlayDecide(AirPlayDecisionInput{Streams: streams, Ext: tc.ext, Subtitle: AirPlaySubtitleText, Burn: true})
			if d.Mode != AirPlayTranscode || !d.AudioCopy {
				t.Fatalf("decision = %+v, want transcoded video with copied audio", d)
			}
			dir := filepath.Join(t.TempDir(), "job")
			job, err := StartAirPlayHLS(t.Context(), source, opts, d, dir)
			if err != nil {
				t.Fatalf("StartAirPlayHLS: %v", err)
			}
			t.Cleanup(func() { _ = job.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := job.Ready(ctx); err != nil {
				t.Fatalf("Ready: %v", err)
			}
			first := firstHLSFragment(t, dir)
			for _, stream := range []string{"v:0", "a:0"} {
				if pts := firstPTS(t, ffprobe, stream, first); pts > 0.3 {
					t.Fatalf("%s starts at %v, want 0", stream, pts)
				}
			}
			for at, want := range map[string]bool{"1": false, "3": true, "5": false} {
				frame, err := exec.Command(ffmpeg, "-loglevel", "error", "-i", first, "-ss", at, "-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "-").Output()
				if err != nil || len(frame) == 0 {
					t.Fatalf("decode frame at %ss: %v", at, err)
				}
				if visible := slices.Max(frame) > 150; visible != want {
					t.Fatalf("caption %ss into the output: visible = %v, want %v", at, visible, want)
				}
			}
		})
	}
}

// firstHLSFragment joins init.mp4 and the first segment into a probe-able MP4.
func firstHLSFragment(t *testing.T, dir string) string {
	t.Helper()
	playlist, err := readMediaPlaylist(filepath.Join(dir, hlsStreamName))
	if err != nil || len(playlist.segments) == 0 {
		t.Fatalf("media playlist: %v %+v", err, playlist)
	}
	var data []byte
	for _, name := range []string{hlsInitName, playlist.segments[0].uri} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	out := filepath.Join(t.TempDir(), "first.mp4")
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return out
}

// Close must stop a stalled FFmpeg, release a waiting Ready and the input.
func TestHLSJobCloseStopsStalledProducer(t *testing.T) {
	ffmpeg := requireFFmpegTools(t)
	reader, writer := io.Pipe()
	dir := filepath.Join(t.TempDir(), "job")
	d := AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, VideoTag: "avc1", AudioCopy: true, AudioCodec: "aac"}
	job, err := StartAirPlayHLS(t.Context(), reader, &TranscodeOptions{FFmpegPath: ffmpeg}, d, dir)
	if err != nil {
		t.Fatalf("StartAirPlayHLS: %v", err)
	}
	readyErr := make(chan error, 1)
	go func() { readyErr <- job.Ready(context.Background()) }()

	start := time.Now()
	if err := job.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > transcodeReapTimeout {
		t.Fatalf("Close took %v", elapsed)
	}
	select {
	case err := <-readyErr:
		if !errors.Is(err, ErrHLSJobClosed) {
			t.Fatalf("Ready after Close = %v, want ErrHLSJobClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ready still blocked after Close")
	}
	if !errors.Is(job.Err(), ErrHLSJobClosed) || job.Complete() {
		t.Fatalf("closed job: err %v, complete %v", job.Err(), job.Complete())
	}
	if _, err := writer.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("input reader not closed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Close left %s: %v", dir, err)
	}
}

// A job that dies before Ready must reach the log once with why: Ready's
// caller may only show the error (GUI dialog), so FFmpeg's stderr tail and,
// when FFmpeg wrote no init.mp4 (Windows CWD bug), the directory listing
// are otherwise lost. Close is no failure.
func TestHLSJobLogsFailure(t *testing.T) {
	tt := []struct {
		name  string
		start func(t *testing.T, dir string, log io.Writer) *HLSJob
		want  []string // substrings of the single ERROR record; nil = none
	}{
		{
			name: "ffmpeg fails",
			start: func(t *testing.T, dir string, log io.Writer) *HLSJob {
				ffmpeg := requireFFmpegTools(t)
				source := filepath.Join(t.TempDir(), "broken.mkv")
				if err := os.WriteFile(source, []byte("not media"), 0o644); err != nil {
					t.Fatal(err)
				}
				d := AirPlayDecision{Mode: AirPlayRemux, VideoCopy: true, AudioCopy: true, AudioCodec: "aac"}
				job, err := StartAirPlayHLS(t.Context(), source, &TranscodeOptions{FFmpegPath: ffmpeg, LogOutput: log}, d, dir)
				if err != nil {
					t.Fatalf("StartAirPlayHLS: %v", err)
				}
				return job
			},
			want: []string{"airplay hls job failed", "Invalid data found"},
		},
		{
			name: "segments without init.mp4",
			start: func(t *testing.T, dir string, log io.Writer) *HLSJob {
				return startTestHLSJob(t, dir, log, func(context.Context) error {
					playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg_00000.m4s\n#EXT-X-ENDLIST\n"
					for name, data := range map[string]string{hlsStreamName: playlist, "seg_00000.m4s": "x"} {
						if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
							return err
						}
					}
					return nil
				})
			},
			want: []string{"airplay hls job failed", ErrHLSNoOutput.Error(), "seg_00000.m4s"},
		},
		{
			name: "closed",
			start: func(t *testing.T, dir string, log io.Writer) *HLSJob {
				job := startTestHLSJob(t, dir, log, func(ctx context.Context) error {
					<-ctx.Done()
					return context.Cause(ctx)
				})
				if err := job.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				return job
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			dir := filepath.Join(t.TempDir(), "job")
			job := tc.start(t, dir, &log)
			t.Cleanup(func() { _ = job.Close() })
			select {
			case <-job.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("job did not end")
			}
			var errs []string
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, `"level":"ERROR"`) {
					errs = append(errs, line)
				}
			}
			switch {
			case tc.want == nil && len(errs) > 0:
				t.Fatalf("unexpected error records: %v", errs)
			case tc.want == nil:
			case len(errs) != 1:
				t.Fatalf("error records = %d, want 1; log:\n%s", len(errs), log.String())
			default:
				for _, want := range tc.want {
					if !strings.Contains(errs[0], want) {
						t.Fatalf("error record lacks %q: %s", want, errs[0])
					}
				}
			}
		})
	}
}

func startTestHLSJob(t *testing.T, dir string, log io.Writer, run func(context.Context) error) *HLSJob {
	t.Helper()
	if err := prepareHLSDir(dir); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	ready := func(j *HLSJob) (bool, error) { return airPlayHLSReady(j, dir, nil, 0, 0, 0) }
	opts := &TranscodeOptions{LogOutput: log}
	return startHLSJob(ctx, cancel, hlsJobSpec{dir: dir, run: run, ready: ready, playlist: hlsStreamName, log: opts.Log(), function: "test"})
}
