package utils

import (
	"cmp"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func mp4TestBox(typ string, payload ...[]byte) []byte {
	var body []byte
	for _, p := range payload {
		body = append(body, p...)
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
	return append(append(out, typ...), body...)
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

// mp4TestTrack builds a trak with one sample entry.
func mp4TestTrack(id, timescale uint32, handler string, entry []byte) []byte {
	tkhd := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhd[12:], id)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], timescale)
	hdlr := append(make([]byte, 8), handler...)
	hdlr = append(hdlr, make([]byte, 13)...)
	stsd := mp4TestBox("stsd", u32(0), u32(1), entry)
	return mp4TestBox("trak",
		mp4TestBox("tkhd", tkhd),
		mp4TestBox("mdia", mp4TestBox("mdhd", mdhd), mp4TestBox("hdlr", hdlr),
			mp4TestBox("minf", mp4TestBox("stbl", stsd))))
}

func mp4TestVisualEntry(typ string, width, height uint16, children ...[]byte) []byte {
	fields := make([]byte, visualSampleEntrySize)
	binary.BigEndian.PutUint16(fields[24:], width)
	binary.BigEndian.PutUint16(fields[26:], height)
	return mp4TestBox(typ, append([][]byte{fields}, children...)...)
}

// mp4TestSegment builds a moof with one traf per track id -> tfdt.
func mp4TestSegment(version byte, tfdts map[uint32]uint64) []byte {
	var trafs [][]byte
	for id, tfdt := range tfdts {
		var decode []byte
		switch version {
		case 1:
			decode = binary.BigEndian.AppendUint64([]byte{1, 0, 0, 0}, tfdt)
		default:
			decode = append([]byte{0, 0, 0, 0}, u32(uint32(tfdt))...)
		}
		trafs = append(trafs, mp4TestBox("traf", mp4TestBox("tfhd", u32(0), u32(id)), mp4TestBox("tfdt", decode)))
	}
	return append(mp4TestBox("moof", append([][]byte{mp4TestBox("mfhd", u32(0), u32(1))}, trafs...)...), mp4TestBox("mdat")...)
}

func readInitFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "airplay", "init", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return data
}

func TestParseInitCodecs(t *testing.T) {
	// DV profile 5 level 6: dv_profile 7 bits, dv_level 6 bits, 3 flags.
	dvcC := mp4TestBox("dvcC", []byte{1, 0, 5 << 1, 6<<3 | 0x5}, make([]byte, 20))
	dvh1 := mp4TestBox("moov", mp4TestTrack(1, 24000, "vide", mp4TestVisualEntry("dvh1", 3840, 2160, dvcC)))
	tt := []struct {
		name       string
		data       []byte
		codecs     string
		resolution string
	}{
		{name: "h264 aac", data: readInitFixture(t, "h264_aac.mp4"), codecs: "avc1.64000a,mp4a.40.2", resolution: "64x48"},
		// Same string FFmpeg's own master playlist uses for this profile.
		{name: "hevc hvc1 eac3", data: readInitFixture(t, "hevc_eac3.mp4"), codecs: "hvc1.1.6.L30.90,ec-3", resolution: "64x48"},
		{name: "h264 ac3", data: readInitFixture(t, "h264_ac3.mp4"), codecs: "avc1.64000a,ac-3", resolution: "64x48"},
		{name: "h264 flac", data: readInitFixture(t, "h264_flac.mp4"), codecs: "avc1.64000a,fLaC", resolution: "64x48"},
		{name: "dolby vision 5", data: dvh1, codecs: "dvh1.05.06", resolution: "3840x2160"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseInit(tc.data)
			if err != nil {
				t.Fatalf("parseInit: %v", err)
			}
			if got := info.codecs(); got != tc.codecs {
				t.Fatalf("codecs = %q, want %q", got, tc.codecs)
			}
			if got := info.resolution(); got != tc.resolution {
				t.Fatalf("resolution = %q, want %q", got, tc.resolution)
			}
		})
	}
}

func TestParseInitRejectsTruncated(t *testing.T) {
	data := readInitFixture(t, "h264_aac.mp4")
	if _, err := parseInit(data[:len(data)/2]); err == nil {
		t.Fatal("parseInit accepted a truncated init segment")
	}
}

func TestSegmentMPEGTSTime(t *testing.T) {
	audio := mp4TestBox("mp4a", make([]byte, 28))
	init := mp4TestBox("moov",
		mp4TestTrack(1, 12800, "vide", mp4TestVisualEntry("avc1", 1280, 720)),
		mp4TestTrack(2, 48000, "soun", audio))
	info, err := parseInit(init)
	if err != nil {
		t.Fatalf("parseInit: %v", err)
	}
	tt := []struct {
		name    string
		segment []byte
		want    uint64
	}{
		{name: "video wins over audio", segment: mp4TestSegment(1, map[uint32]uint64{1: 5 * 12800, 2: 7 * 48000}), want: 5 * mpegtsClock},
		{name: "32-bit tfdt", segment: mp4TestSegment(0, map[uint32]uint64{1: 12800 / 2}), want: mpegtsClock / 2},
		{name: "audio only", segment: mp4TestSegment(1, map[uint32]uint64{2: 2 * 48000}), want: 2 * mpegtsClock},
		{name: "64-bit tfdt past 2^32", segment: mp4TestSegment(1, map[uint32]uint64{1: 40000 * 12800}), want: 40000 * mpegtsClock % (1 << 33)},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			times, err := segmentDecodeTimes(tc.segment)
			if err != nil {
				t.Fatalf("segmentDecodeTimes: %v", err)
			}
			got, ok := info.mpegtsTime(times)
			if !ok || got != tc.want {
				t.Fatalf("mpegtsTime = %d, %v; want %d", got, ok, tc.want)
			}
		})
	}
}

func TestHLSPlaylistsGolden(t *testing.T) {
	tt := []struct {
		name string
		got  []byte
		want string
	}{
		{
			name: "master without subtitles",
			got:  masterPlaylist(hlsVariant{uri: "stream.m3u8", codecs: "hvc1.1.6.L93.90,ec-3", bandwidth: 3000000, resolution: "1920x1080"}, nil),
			want: "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=3000000,CODECS=\"hvc1.1.6.L93.90,ec-3\",RESOLUTION=1920x1080\n" +
				"stream.m3u8\n",
		},
		{
			name: "master with WebVTT rendition",
			got:  masterPlaylist(hlsVariant{uri: "stream.m3u8", codecs: "avc1.640028,mp4a.40.2", bandwidth: 3000000, resolution: "1280x720"}, &subsRendition{name: "Subtitles", lang: "en"}),
			want: "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
				"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"Subtitles\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI=\"subs.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=3000000,CODECS=\"avc1.640028,mp4a.40.2\",RESOLUTION=1280x720,SUBTITLES=\"subs\"\n" +
				"stream.m3u8\n",
		},
		{
			// TARGETDURATION must cover the rounded EXTINF or players reject it.
			name: "subtitle playlist",
			got:  subtitlePlaylist(5400.25),
			want: "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:5401\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
				"#EXTINF:5400.250,\nsubs.vtt\n#EXT-X-ENDLIST\n",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if string(tc.got) != tc.want {
				t.Fatalf("playlist =\n%s\nwant\n%s", tc.got, tc.want)
			}
		})
	}
}

func TestWithTimestampMap(t *testing.T) {
	const cue = "00:01.000 --> 00:02.000\nHello\n"
	const want = "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n" + cue
	tt := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain header", in: "WEBVTT\n\n" + cue, want: want},
		{name: "BOM and CRLF", in: "\uFEFFWEBVTT\r\n\r\n" + strings.ReplaceAll(cue, "\n", "\r\n"), want: want},
		{name: "existing map replaced", in: "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:1,LOCAL:00:00:00.000\n\n" + cue, want: want},
		{name: "header metadata kept", in: "WEBVTT - go2tv\nKind: captions\n\n" + cue, want: "WEBVTT - go2tv\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\nKind: captions\n\n" + cue},
		{name: "missing header", in: cue, want: want},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(withTimestampMap([]byte(tc.in), 900000)); got != tc.want {
				t.Fatalf("withTimestampMap =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestShiftWebVTT(t *testing.T) {
	in := "WEBVTT\n\nSTYLE\n::cue { color: yellow }\n\n" +
		"00:00:03.000 --> 00:00:04.000\nGone\n\n" +
		"00:00:04.000 --> 00:00:06.000 line:90%\nSpans\n\n" +
		"00:01:00.250 --> 00:01:01.000\nLater\n"
	want := "WEBVTT\n\nSTYLE\n::cue { color: yellow }\n\n" +
		"00:00:00.000 --> 00:00:01.500 line:90%\nSpans\n\n" +
		"00:00:55.750 --> 00:00:56.500\nLater\n"
	if got := string(shiftWebVTT([]byte(in), 4500)); got != want {
		t.Fatalf("shiftWebVTT =\n%q\nwant\n%q", got, want)
	}
}

// macOS receivers drop a cue running at a seek target: every whole second a
// cue spans must start a piece of it.
func TestSplitWebVTTCues(t *testing.T) {
	tt := []struct {
		name  string
		in    string
		limit int64 // media end in ms; 0 = 10s
		want  string
	}{
		{
			name: "long cue restarts every second",
			in:   "WEBVTT\n\n00:00:01.500 --> 00:00:03.200 line:90%\nLong\nline\n",
			want: "WEBVTT\n\n00:00:01.500 --> 00:00:02.000 line:90%\nLong\nline\n\n" +
				"00:00:02.000 --> 00:00:03.000 line:90%\nLong\nline\n\n" +
				"00:00:03.000 --> 00:00:03.200 line:90%\nLong\nline\n",
		},
		{
			name: "overlapping cues ordered by start with unique ids",
			in:   "WEBVTT\n\na\n00:00:00.000 --> 00:00:02.000\nA\n\nb\n00:00:00.500 --> 00:00:01.500\nB\n",
			want: "WEBVTT\n\na\n00:00:00.000 --> 00:00:01.000\nA\n\nb\n00:00:00.500 --> 00:00:01.000\nB\n\n" +
				"a-2\n00:00:01.000 --> 00:00:02.000\nA\n\nb-2\n00:00:01.000 --> 00:00:01.500\nB\n",
		},
		{
			name: "metadata kept and short cue untouched",
			in:   "WEBVTT\n\nSTYLE\n::cue { color: yellow }\n\n00:00:04.000 --> 00:00:04.500\nShort\n",
			want: "WEBVTT\n\nSTYLE\n::cue { color: yellow }\n\n00:00:04.000 --> 00:00:04.500\nShort\n",
		},
		{
			// A cue to 99:59:59 must not become ~360k pieces.
			name:  "cue past the media end stays whole beyond it",
			in:    "WEBVTT\n\n00:00:01.500 --> 99:59:59.999\nForever\n",
			limit: 3000,
			want: "WEBVTT\n\n00:00:01.500 --> 00:00:02.000\nForever\n\n" +
				"00:00:02.000 --> 00:00:03.000\nForever\n\n" +
				"00:00:03.000 --> 99:59:59.999\nForever\n",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(splitWebVTTCues([]byte(tc.in), 1000, cmp.Or(tc.limit, 10000))); got != tc.want {
				t.Fatalf("splitWebVTTCues =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// The master gates Ready: it appears only with a listed segment, and the
// WebVTT rendition maps the output start (origin) to the first decode time,
// cues split on whole seconds.
func TestAirPlayHLSReadyWritesMasterAndSubtitles(t *testing.T) {
	initData := readInitFixture(t, "h264_aac.mp4")
	info, err := parseInit(initData)
	if err != nil {
		t.Fatalf("parseInit: %v", err)
	}
	video, ok := info.track("vide")
	if !ok {
		t.Fatal("fixture has no video track")
	}
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write(hlsInitName, string(initData))
	write(hlsStreamName, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n")
	vtt := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nBefore\n\n00:00:12.000 --> 00:00:14.000\nAfter\n")
	j := &HLSJob{dir: dir, ready: make(chan struct{}), done: make(chan struct{})}

	ok, err = airPlayHLSReady(j, dir, vtt, 600, 8, 0)
	if err != nil || ok {
		t.Fatalf("ready without segments = %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, hlsMasterName)); !os.IsNotExist(err) {
		t.Fatalf("master written before the first segment: %v", err)
	}

	// Copy seek to 10s landed on the 8s keyframe; output decode starts at 0.5s.
	write("seg_00000.m4s", string(mp4TestSegment(1, map[uint32]uint64{video.id: uint64(video.timescale) / 2})))
	write(hlsStreamName, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000000,\nseg_00000.m4s\n")
	ok, err = airPlayHLSReady(j, dir, vtt, 600, 8, 0)
	if err != nil || !ok {
		t.Fatalf("ready with a segment = %v, %v", ok, err)
	}
	if !j.subtitles {
		t.Fatal("job does not report its subtitle rendition")
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}
	master := read(hlsMasterName)
	for _, want := range []string{`CODECS="avc1.64000a,mp4a.40.2"`, `SUBTITLES="subs"`, `URI="subs.m3u8"`, "RESOLUTION=64x48"} {
		if !strings.Contains(master, want) {
			t.Fatalf("master lacks %s:\n%s", want, master)
		}
	}
	wantVTT := "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:45000,LOCAL:00:00:00.000\n\n00:00:04.000 --> 00:00:05.000\nAfter\n\n00:00:05.000 --> 00:00:06.000\nAfter\n"
	if got := read(hlsSubsVTT); got != wantVTT {
		t.Fatalf("subs.vtt =\n%q\nwant\n%q", got, wantVTT)
	}
	if got := read(hlsSubsPlaylist); !strings.Contains(got, "#EXTINF:592.000,") {
		t.Fatalf("subtitle playlist must cover the remaining 592s:\n%s", got)
	}
}

// A receiver started inside an EVENT playlist needs media listed well past
// the start: macOS sat black a target duration with two 8.3s segments past
// a start 8s in (verified live).
func TestAirPlayHLSReadyWaitsPastReceiverStart(t *testing.T) {
	initData := readInitFixture(t, "h264_aac.mp4")
	seg := mp4TestSegment(1, map[uint32]uint64{1: 0})
	playlist := func(segments int, endList bool) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:8\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n")
		for i := range segments {
			b.WriteString("#EXTINF:8.333000,\nseg_0000" + strconv.Itoa(i) + ".m4s\n")
		}
		if endList {
			b.WriteString("#EXT-X-ENDLIST\n")
		}
		return b.String()
	}
	tt := []struct {
		name     string
		start    float64
		segments int
		endList  bool
		want     bool
	}{
		{name: "start at 0 needs one segment", segments: 1, want: true},
		{name: "start 8s in waits past two segments", start: 8, segments: 2},
		{name: "start 8s in with three target durations after it", start: 8, segments: 4, want: true},
		{name: "finished output starts whatever is listed", start: 8, segments: 1, endList: true, want: true},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{hlsInitName: string(initData), hlsStreamName: playlist(tc.segments, tc.endList)}
			for i := range tc.segments {
				files["seg_0000"+strconv.Itoa(i)+".m4s"] = string(seg)
			}
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			j := &HLSJob{dir: dir, ready: make(chan struct{}), done: make(chan struct{})}
			ok, err := airPlayHLSReady(j, dir, nil, 90, 58, tc.start)
			if err != nil || ok != tc.want {
				t.Fatalf("airPlayHLSReady = %v, %v; want %v", ok, err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(dir, hlsMasterName)); os.IsNotExist(err) == tc.want {
				t.Fatalf("master written = %v, want %v", !os.IsNotExist(err), tc.want)
			}
		})
	}
}
