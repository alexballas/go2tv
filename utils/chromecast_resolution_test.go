package utils

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A variant advertised above the Chromecast's output is refused and nothing
// plays: 1924 is a 1920 film with a 481:480 pixel aspect ratio.
func TestChromecastAdvertisedResolutionFitsAnyOutput(t *testing.T) {
	tt := []struct {
		name          string
		width, height int
		want          string
	}{
		{name: "1080p", width: 1920, height: 1080, want: "1280x720"},
		{name: "wider than 1080p output", width: 1924, height: 1040, want: "1280x691"},
		{name: "4:3", width: 1440, height: 1080, want: "960x720"},
		{name: "portrait", width: 608, height: 1080, want: "405x720"},
		{name: "small video is not enlarged", width: 640, height: 480, want: "640x480"},
		{name: "no video size", want: ""},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := chromecastAdvertisedResolution(tc.width, tc.height); got != tc.want {
				t.Fatalf("chromecastAdvertisedResolution(%d, %d) = %q, want %q", tc.width, tc.height, got, tc.want)
			}
		})
	}
}

// The receiver stretches the picture to the advertised aspect ratio, so a
// 16:10 desktop must not be advertised as 16:9.
func TestChromecastScreencastMaster(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	tt := []struct {
		name  string
		size  string
		audio bool
		want  string
	}{
		{name: "16:10 desktop with audio", size: "1728x1080", audio: true, want: `CODECS="avc1.4D4028,mp4a.40.2",RESOLUTION=1152x720`},
		{name: "silent 16:9 desktop", size: "1920x1080", want: `CODECS="avc1.4D4028",RESOLUTION=1280x720`},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{"-v", "error", "-f", "lavfi", "-i", "color=s=" + tc.size + ":r=10:d=1"}
			if tc.audio {
				args = append(args, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-shortest", "-c:a", "aac")
			}
			args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
				"-f", "hls", "-hls_flags", "omit_endlist", "-hls_segment_filename", filepath.Join(dir, "segment_%03d.ts"), filepath.Join(dir, "playlist.m3u8"))
			if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
				t.Skipf("FFmpeg cannot make the capture: %v: %s", err, out)
			}
			name, err := WriteChromecastScreencastMaster(t.Context(), ffmpeg, dir, "playlist.m3u8")
			if err != nil {
				t.Fatalf("WriteChromecastScreencastMaster: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if got := string(data); !strings.Contains(got, tc.want) || !strings.HasSuffix(got, "\nplaylist.m3u8\n") {
				t.Fatalf("master playlist = %q, want %s and the live playlist", got, tc.want)
			}
		})
	}
}
