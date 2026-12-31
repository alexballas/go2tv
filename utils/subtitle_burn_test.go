package utils

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	textunicode "golang.org/x/text/encoding/unicode"
)

func TestUTF8SubtitleFileNormalizesSRTCueTimes(t *testing.T) {
	const cueText = "00:04 --> 00:05"
	const canonical = "00:00:01,000 --> 00:00:02,000"

	for _, tt := range []struct {
		name, timing, eol string
		rewritten         bool
	}{
		{"missing spaces", "00:00:01,000-->00:00:02,000", "\r\n", true},
		{"missing hours", "00:01,000 --> 00:02,000", "\n", true},
		{"missing fractions", "00:00:01 --> 00:00:02", "\n", true},
		{"already canonical", canonical, "\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "captions.srt")
			cue := func(timing string) []byte {
				return []byte("1" + tt.eol + timing + tt.eol + cueText + tt.eol)
			}
			if err := os.WriteFile(path, cue(tt.timing), 0600); err != nil {
				t.Fatal(err)
			}
			prepared, err := utf8SubtitleFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if prepared != path {
				t.Cleanup(func() { _ = os.Remove(prepared) })
			}
			if (prepared != path) != tt.rewritten {
				t.Fatalf("got path %q for %q; want rewritten = %t", prepared, path, tt.rewritten)
			}
			got, err := os.ReadFile(prepared)
			if err != nil {
				t.Fatal(err)
			}
			if want := cue(canonical); !bytes.Equal(got, want) {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

const styledBurnASS = `[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 180
ScaledBorderAndShadow: yes

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Sign,Go Mono,18,&H0000FF00,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1.5,0,7,5,5,5,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 3,0:00:01.00,0:00:14.00,Sign,Actor,0,0,0,,{\move(10,25,100,25,0,13000)\fad(1000,1000)}Moving sign
Dialogue: 4,0:00:01.00,0:00:14.00,Sign,Actor,0,0,0,,{\an9\pos(310,10)\c&H0000FF&\b1\fs12}Right, smaller
Dialogue: 2,0:00:01.00,0:00:14.00,Sign,Actor,0,0,0,,{\an7\pos(10,80)\p1\c&HFF0000&}m 0 0 l 20 0 20 20 0 20
`

const styledBurnSSA = `[Script Info]
ScriptType: v4.00
PlayResX: 320
PlayResY: 180
[V4 Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, TertiaryColour, BackColour, Bold, Italic, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, AlphaLevel, Encoding
Style: Sign,Go Mono,18,65280,255,0,0,0,0,1,1.5,0,5,5,5,5,0,1
[Events]
Format: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: Marked=0,0:00:01.00,0:00:14.00,Sign,Actor,0,0,0,,{\move(10,25,100,25,0,13000)\fad(1000,1000)}Moving sign
Dialogue: Marked=0,0:00:01.00,0:00:14.00,Sign,Actor,0,0,0,,{\an9\pos(310,10)\c&H0000FF&\b1\fs12}Right, smaller
`

func styledSubtitleFixture(t *testing.T) (string, string, string) {
	t.Helper()
	return styledSubtitleScriptFixture(t, styledBurnASS, ".ass")
}

func styledSubtitleScriptFixture(t *testing.T, script, extension string) (string, string, string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	if !ffmpegFilterAvailable(ffmpeg, "subtitles") {
		t.Skip("libass unavailable")
	}
	dir := t.TempDir()
	subs := filepath.Join(dir, "sign"+extension)
	font := filepath.Join(dir, "attached.ttf")
	for path, data := range map[string][]byte{subs: []byte(script), font: gomono.TTF} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	media := filepath.Join(dir, "styled.mkv")
	command := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=320x180:rate=2:duration=15",
		"-i", subs, "-map", "0:v", "-map", "1:s", "-c:v", "mpeg4", "-g", "2", "-c:s", "copy", "-attach", font,
		"-metadata:s:t", "mimetype=application/x-truetype-font", media)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create styled fixture: %v: %s", err, output)
	}
	return ffmpeg, media, subs
}

type captionFileSource struct {
	path string
	size int64
}

func (s captionFileSource) Open(context.Context) (io.ReadSeekCloser, error) { return os.Open(s.path) }
func (s captionFileSource) URL() string                                     { return s.path }
func (s captionFileSource) MIME() string                                    { return "video/x-matroska" }
func (s captionFileSource) Size() int64                                     { return s.size }

// Compare rendered pixels against native libass, including attached font
// selection, simultaneous signs, drawings and animation after a window/seek.
func TestTorrentASSBurnMatchesOriginalRendering(t *testing.T) {
	tt := []struct{ name, script, extension string }{
		{"ASS", styledBurnASS, ".ass"}, {"SSA", styledBurnSSA, ".ssa"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg, media, _ := styledSubtitleScriptFixture(t, tc.script, tc.extension)
			checkTorrentStyledRendering(t, ffmpeg, media)
		})
	}
}

func TestLocalTextBurnPreservesAttachedFonts(t *testing.T) {
	tt := []struct{ name, text string }{
		{name: "attached font", text: `<font face="Go Mono">Attached caption font</font>`},
		{name: "default font", text: "Default caption font"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg, media, _ := styledSubtitleScriptFixture(t, "1\n00:00:01,000 --> 00:00:14,000\n"+tc.text+"\n", ".srt")
			if !ffmpegFilterAvailable(ffmpeg, "scale2ref") {
				t.Skip("overlay filters unavailable")
			}
			selected, err := EmbeddedSubtitleForBurn(ffmpeg, media, 0)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := &TranscodeOptions{FFmpegPath: ffmpeg, EmbeddedSubtitle: selected, SubtitleSize: SubtitleSizeMedium, SeekSeconds: 2}
			burn, err := prepareSubtitleBurn(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer burn.cleanup()
			if burn.overlay == "" {
				t.Fatal("local subtitle windows unavailable")
			}
			actualBytes, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "image2pipe", "-framerate", "25", "-c:v", "png", "-probesize", "32", "-analyzeduration", "0", "-i", burn.overlay,
				"-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1").Output()
			if err != nil {
				t.Fatalf("render caption window: %v", err)
			}
			actual, err := png.Decode(bytes.NewReader(actualBytes))
			if err != nil {
				t.Fatal(err)
			}
			filter := fmt.Sprintf("setpts=PTS+2/TB,subtitles='%s':si=0%s:alpha=1", escapeFFmpegPath(media), subtitleBurnStyle(opts.SubtitleSize))
			reference := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=c=black@0:size=320x180:rate=25:duration=1,format=rgba", "-vf", filter,
				"-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1")
			setSysProcAttr(reference)
			originalBytes, err := reference.Output()
			if err != nil {
				t.Fatalf("render original captions: %v", err)
			}
			original, err := png.Decode(bytes.NewReader(originalBytes))
			if err != nil {
				t.Fatal(err)
			}
			if actual.Bounds() != original.Bounds() {
				t.Fatalf("caption canvas = %v, want %v", actual.Bounds(), original.Bounds())
			}
			visible := false
			for y := range original.Bounds().Dy() {
				for x := range original.Bounds().Dx() {
					_, _, _, want := original.At(x, y).RGBA()
					_, _, _, got := actual.At(x, y).RGBA()
					visible = visible || want > 0
					if got != want {
						t.Fatalf("caption font differs at (%d,%d): alpha=%d want %d", x, y, got, want)
					}
				}
			}
			if !visible {
				t.Fatal("reference lacks captions")
			}
		})
	}
}

func checkTorrentStyledRendering(t *testing.T, ffmpeg, media string) {
	t.Helper()
	info, err := os.Stat(media)
	if err != nil {
		t.Fatal(err)
	}
	source := captionFileSource{path: media, size: info.Size()}
	tt := []struct {
		name        string
		seek, frame int
	}{
		{name: "before captions"},
		{name: "initial styling", seek: 2},
		{name: "seek at window boundary", seek: 10},
		{name: "seek during motion", seek: 11},
		{name: "expired captions", seek: 14},
		{name: "continuous playback across window boundary", frame: 250},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			opts := &TranscodeOptions{FFmpegPath: ffmpeg, TorrentSource: source, SeekSeconds: tc.seek}
			burn, err := prepareSubtitleBurn(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer burn.cleanup()
			request := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "image2pipe", "-framerate", "25", "-c:v", "png", "-probesize", "32", "-analyzeduration", "0", "-i", burn.overlay, "-vf", fmt.Sprintf("select='eq(n,%d)'", tc.frame), "-vsync", "0", "-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1")
			actualBytes, err := request.Output()
			if err != nil {
				t.Fatalf("render caption window: %v", err)
			}
			actual, err := png.Decode(bytes.NewReader(actualBytes))
			if err != nil {
				t.Fatal(err)
			}
			at := float64(tc.seek) + float64(tc.frame)/25
			filter := fmt.Sprintf("setpts=PTS+%.9f/TB,subtitles='%s':si=0:alpha=1", at, escapeFFmpegPath(media))
			reference := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=c=black@0:size=320x180:rate=25:duration=1,format=rgba", "-vf", filter, "-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1")
			setSysProcAttr(reference)
			originalBytes, err := reference.Output()
			if err != nil {
				t.Fatalf("render reference: %v", err)
			}
			original, err := png.Decode(bytes.NewReader(originalBytes))
			if err != nil {
				t.Fatal(err)
			}
			if actual.Bounds() != original.Bounds() {
				t.Fatalf("canvas=%v want %v", actual.Bounds(), original.Bounds())
			}
			visible := false
			for y := range 180 {
				for x := range 320 {
					r, g, b, a := original.At(x, y).RGBA()
					visible = visible || a > 0
					ar, ag, ab, aa := actual.At(x, y).RGBA()
					if r != ar || g != ag || b != ab || a != aa {
						t.Fatalf("styling differs at (%d,%d): %v vs %v", x, y, actual.At(x, y), original.At(x, y))
					}
				}
			}
			if at > 0 && at < 14 && !visible {
				t.Fatal("reference unexpectedly lacks styled captions")
			}
		})
	}
}

func TestLocalTextBurnRendersSelectedCaptionsAfterLateSeek(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil || !ffmpegFilterAvailable(ffmpeg, "subtitles") || !ffmpegFilterAvailable(ffmpeg, "scale2ref") {
		t.Skip("subtitle filters unavailable")
	}
	dir := t.TempDir()
	first, second, long := filepath.Join(dir, "first.srt"), filepath.Join(dir, "second.srt"), filepath.Join(dir, "long.srt")
	for path, text := range map[string]string{
		first:  "1\n00:00:01,000 --> 00:00:03,000\nOther track\n",
		second: "1\n00:01:18,000 --> 00:01:22,000\nSelected caption after seek\n",
		long:   "1\n00:00:00,000 --> 00:03:15,000\nLong caption overlaps seek\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	media := filepath.Join(dir, "late-captions.mkv")
	fixture := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=320x180:rate=1:duration=220",
		"-i", first, "-i", second, "-i", long, "-map", "0:v", "-map", "1:s", "-map", "2:s", "-map", "3:s", "-c:v", "mpeg4", "-g", "1", "-c:s", "copy", media)
	if output, err := fixture.CombinedOutput(); err != nil {
		t.Fatalf("create late-caption fixture: %v: %s", err, output)
	}
	unindexed := filepath.Join(dir, "unindexed-captions.mkv")
	remux := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-i", media, "-map", "0", "-c", "copy", "-live", "1", unindexed)
	if output, err := remux.CombinedOutput(); err != nil {
		t.Fatalf("create unindexed-caption fixture: %v: %s", err, output)
	}
	tt := []struct {
		name        string
		track, seek int
		visible     bool
		unindexed   bool
	}{
		{name: "selected track after seek", track: 1, seek: 80, visible: true},
		{name: "other track stays absent", seek: 80},
		{name: "expired caption stays absent", track: 1, seek: 85},
		{name: "long caption overlaps late seek", track: 2, seek: 180, visible: true},
		{name: "expired long caption stays absent", track: 2, seek: 196},
		{name: "unindexed long caption overlaps seek", track: 2, seek: 180, visible: true, unindexed: true},
		{name: "unindexed expired caption stays absent", track: 2, seek: 196, unindexed: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			path := media
			if tc.unindexed {
				path = unindexed
			}
			selected, err := EmbeddedSubtitleForBurnContext(ctx, ffmpeg, path, tc.track)
			if err != nil || selected == nil {
				t.Fatalf("select track: %+v, %v", selected, err)
			}
			burn, err := prepareSubtitleBurn(ctx, &TranscodeOptions{FFmpegPath: ffmpeg, EmbeddedSubtitle: selected, SeekSeconds: tc.seek})
			if err != nil {
				t.Fatal(err)
			}
			defer burn.cleanup()
			if burn.overlay == "" {
				t.Fatal("local subtitle windows unavailable")
			}
			args := []string{"-v", "error", "-f", "image2pipe", "-framerate", "25", "-c:v", "png", "-probesize", "32", "-analyzeduration", "0", "-i", burn.overlay}
			args = append(args, "-frames:v", "1", "-c:v", "png", "-threads", "1", "-f", "image2pipe", "pipe:1")
			command := exec.CommandContext(ctx, ffmpeg, args...)
			data, err := command.Output()
			if err != nil {
				t.Fatalf("render caption after seek: %v", err)
			}
			frame, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			visible := false
			for y := range frame.Bounds().Dy() {
				for x := range frame.Bounds().Dx() {
					_, _, _, alpha := frame.At(x, y).RGBA()
					visible = visible || alpha > 0
				}
			}
			if visible != tc.visible {
				t.Fatalf("caption visible = %v, want %v", visible, tc.visible)
			}
		})
	}
}

func TestASSCaptionsConvertForReceiverPlayback(t *testing.T) {
	ffmpeg, _, path := styledSubtitleFixture(t)
	data, err := SubtitlesForPlayback(path, 10, ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("WEBVTT")) || !bytes.Contains(data, []byte("Moving sign")) || !bytes.Contains(data, []byte("00:00:00.000 --> 00:00:04.000")) {
		t.Fatalf("receiver captions missing or seek incorrect: %s", data)
	}
	if _, err := SubtitlesForPlayback(path, 0, filepath.Join(t.TempDir(), "missing-ffmpeg")); err == nil {
		t.Fatal("missing converter accepted")
	}
}

func TestLocalASSBurnPreservesTypesetting(t *testing.T) {
	ffmpeg, media, subs := styledSubtitleFixture(t)
	copied := filepath.Join(t.TempDir(), "copied.ass")
	if err := os.WriteFile(copied, []byte(styledBurnASS), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := EmbeddedSubtitleForBurn(ffmpeg, media, 0)
	if err != nil || selected == nil {
		t.Fatalf("select original ASS track: %+v, %v", selected, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tt := []struct {
		name string
		opts TranscodeOptions
	}{
		{name: "embedded with attached font", opts: TranscodeOptions{EmbeddedSubtitle: selected}},
		{name: "external with adjacent font", opts: TranscodeOptions{SubsPath: subs}},
		{name: "copied external retains original font directory", opts: TranscodeOptions{SubsPath: copied, SubtitleFontsDir: filepath.Dir(subs)}},
	}
	for i := range tt {
		tc := &tt[i]
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.FFmpegPath, tc.opts.SubtitleSize = ffmpeg, SubtitleSizeLarge
			burn, err := prepareSubtitleBurn(ctx, &tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer burn.cleanup()
			render := func(filter string) []byte {
				command := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=c=black:size=320x180:rate=25:duration=1",
					"-vf", "setpts=PTS+2/TB,"+filter, "-frames:v", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
				data, err := command.Output()
				if err != nil {
					t.Fatalf("render local captions: %v", err)
				}
				return data
			}
			original := render(fmt.Sprintf("subtitles='%s':si=0", escapeFFmpegPath(media)))
			actual := render(burn.filter)
			if !bytes.Equal(actual, original) {
				t.Fatal("local burn changed original fonts, layout or style")
			}
		})
	}
}

// Burned captions must look as if the file were UTF-8, whatever its charset.
func TestBurnedCaptionCharsetsWithFFmpeg(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	if !ffmpegFilterAvailable(ffmpeg, "subtitles") {
		t.Skip("libass unavailable")
	}
	utf16 := textunicode.UTF16(textunicode.LittleEndian, textunicode.UseBOM)
	tt := []struct {
		name, extension, text, want string
		encode                      func([]byte) ([]byte, error)
	}{
		{name: "GBK", extension: ".srt", text: "你好，今天怎么样？我不知道该怎么办。", encode: simplifiedchinese.GBK.NewEncoder().Bytes},
		{name: "Windows-1250", extension: ".srt", text: "Cześć, jak się masz? Nie wiem, co się dzieje.", encode: charmap.Windows1250.NewEncoder().Bytes},
		{name: "Windows-1251 ASS", extension: ".ass", text: "Привет, как дела?", encode: charmap.Windows1251.NewEncoder().Bytes},
		{name: "UTF-16", extension: ".srt", text: "Привет, как дела?", encode: utf16.NewEncoder().Bytes},
		{name: "UTF-16 ASS", extension: ".ass", text: "Привет, как дела?", encode: utf16.NewEncoder().Bytes},
		{name: "UTF-8 after a long ASCII header", extension: ".ass", text: "Où est-il allé ?", encode: encoding.Nop.NewEncoder().Bytes},
		{
			name: "UTF-8 with a damaged character", extension: ".srt", text: "Привет, как дела?", want: "\uFFFDривет, как дела?",
			encode: func(data []byte) ([]byte, error) {
				return bytes.Replace(data, []byte("П"), []byte{0xd0}, 1), nil
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			// Both paths reach the filter, apostrophe included.
			dir, temp := filepath.Join(t.TempDir(), "it's"), filepath.Join(t.TempDir(), "it's")
			for _, path := range []string{dir, temp} {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("TMPDIR", temp)
			t.Setenv("TMP", temp) // Windows
			write := func(name, text string, encode func([]byte) ([]byte, error)) string {
				t.Helper()
				script := "1\n00:00:01,000 --> 00:00:14,000\n" + text + "\n"
				if tc.extension == ".ass" {
					script = assConversionScript("Dialogue: 0,0:00:01.00,0:00:14.00,Default,,0,0,0,," + text)
				}
				data, err := encode([]byte(script))
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, name+tc.extension)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			render := func(filter string) []byte {
				t.Helper()
				frame, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=c=black:size=640x360:rate=25:duration=1",
					"-vf", "setpts=PTS+2/TB,"+filter, "-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1").Output()
				if err != nil {
					t.Fatalf("burn captions: %v", err)
				}
				return frame
			}
			reference := fmt.Sprintf("subtitles='%s'", escapeFFmpegPath(write("utf-8", cmp.Or(tc.want, tc.text), encoding.Nop.NewEncoder().Bytes)))
			if tc.extension == ".srt" {
				reference += subtitleBurnStyle(SubtitleSizeMedium)
			}
			want := render(reference)
			if slices.Max(want) < 150 {
				t.Fatal("reference lacks captions")
			}
			burn, err := prepareSubtitleBurn(t.Context(), &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: write("captions", tc.text, tc.encode), SubtitleSize: SubtitleSizeMedium})
			t.Cleanup(burn.cleanup)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(render(burn.filter), want) {
				t.Fatal("captions differ from the same text in UTF-8")
			}
			burn.cleanup()
			if left, err := os.ReadDir(temp); err != nil || len(left) > 0 {
				t.Fatalf("temporary files left: %v, %v", left, err)
			}
		})
	}
}

// FFmpeg cannot open a subtitle file without text, which would end the cast.
func TestBlankSubtitleFileIsNotBurned(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	subs := filepath.Join(t.TempDir(), "blank.srt")
	if err := os.WriteFile(subs, []byte("\ufeff\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	burn, err := prepareSubtitleBurn(t.Context(), &TranscodeOptions{FFmpegPath: ffmpeg, SubsPath: subs})
	defer burn.cleanup()
	if burn.enabled() != "" {
		t.Fatalf("blank file burned with %q, error %v", burn.enabled(), err)
	}
}

func TestSubtitleFontsSkipAdjacentMedia(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "attached.TTF"), gomono.TTF, 0600); err != nil {
		t.Fatal(err)
	}
	sparseFile := func(name string, size int64) {
		t.Helper()
		file, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		err = file.Truncate(size)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("create sparse fixture: %v, %v", err, closeErr)
		}
	}
	sparseFile("large-video.mkv", 96<<20)
	assets, err := copySubtitleFonts(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(assets) })
	entries, err := os.ReadDir(assets)
	if err != nil || len(entries) != 1 {
		t.Fatalf("font staging included media: %v, %v", entries, err)
	}
	font, err := os.ReadFile(filepath.Join(assets, entries[0].Name()))
	if err != nil || !bytes.Equal(font, gomono.TTF) {
		t.Fatalf("staged font differs: %v", err)
	}
	sparseFile("z-oversized.ttf", maxSubtitleFontSize+1)
	failedAssets, err := copySubtitleFonts(context.Background(), dir)
	if err == nil {
		t.Fatal("oversized font accepted")
	}
	if _, err := os.Stat(failedAssets); !os.IsNotExist(err) {
		t.Fatalf("failed staging leaked assets: %v", err)
	}
}
