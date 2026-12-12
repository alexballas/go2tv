package utils

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// AirPlaySubtitlePlaylist is the WebVTT rendition playlist StartAirPlayHLS
// writes beside the master playlist when the item has subtitles.
const AirPlaySubtitlePlaylist = hlsSubsPlaylist

// ErrMalformedMP4 reports an fMP4 init or media segment that cannot be parsed.
var ErrMalformedMP4 = errors.New("malformed fMP4")

const (
	hlsMasterName   = "master.m3u8"
	hlsStreamName   = "stream.m3u8"
	hlsInitName     = "init.mp4"
	hlsSubsPlaylist = "subs.m3u8"
	hlsSubsVTT      = "subs.vtt"
	// mpegtsClock is the 90 kHz MPEG-TS timescale used by X-TIMESTAMP-MAP.
	mpegtsClock = 90000
)

type mp4Box struct {
	typ  string
	data []byte
}

// mp4Boxes splits b into sibling boxes (payload only, header stripped).
func mp4Boxes(b []byte) ([]mp4Box, error) {
	var boxes []mp4Box
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, fmt.Errorf("mp4Boxes: %w: truncated header", ErrMalformedMP4)
		}
		size, header := uint64(binary.BigEndian.Uint32(b)), uint64(8)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return nil, fmt.Errorf("mp4Boxes: %w: truncated large size", ErrMalformedMP4)
			}
			size, header = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < header || size > uint64(len(b)) {
			return nil, fmt.Errorf("mp4Boxes: %w: box %q size %d", ErrMalformedMP4, b[4:8], size)
		}
		boxes = append(boxes, mp4Box{typ: string(b[4:8]), data: b[header:size]})
		b = b[size:]
	}
	return boxes, nil
}

// mp4Child returns the payload of the first box at path below b.
func mp4Child(b []byte, path ...string) ([]byte, bool) {
	for _, name := range path {
		boxes, err := mp4Boxes(b)
		if err != nil {
			return nil, false
		}
		found := false
		for _, box := range boxes {
			if box.typ == name {
				b, found = box.data, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return b, true
}

// mp4Track is one track of an fMP4 init segment.
type mp4Track struct {
	id        uint32
	handler   string // "vide" or "soun"
	timescale uint32
	codec     string // RFC 6381 codec string
	width     int
	height    int
}

type mp4Init struct {
	tracks []mp4Track
}

// parseInit reads track ids, timescales, sizes and RFC 6381 codec strings
// from an fMP4 init segment.
func parseInit(data []byte) (mp4Init, error) {
	moov, ok := mp4Child(data, "moov")
	if !ok {
		return mp4Init{}, fmt.Errorf("parseInit: %w: no moov", ErrMalformedMP4)
	}
	boxes, err := mp4Boxes(moov)
	if err != nil {
		return mp4Init{}, fmt.Errorf("parseInit: %w", err)
	}
	var init mp4Init
	for _, box := range boxes {
		if box.typ != "trak" {
			continue
		}
		track, err := parseTrack(box.data)
		if err != nil {
			return mp4Init{}, fmt.Errorf("parseInit: %w", err)
		}
		init.tracks = append(init.tracks, track)
	}
	if len(init.tracks) == 0 {
		return mp4Init{}, fmt.Errorf("parseInit: %w: no tracks", ErrMalformedMP4)
	}
	return init, nil
}

func parseTrack(trak []byte) (mp4Track, error) {
	var t mp4Track
	tkhd, ok := mp4Child(trak, "tkhd")
	if !ok || len(tkhd) < 4 {
		return t, fmt.Errorf("%w: no tkhd", ErrMalformedMP4)
	}
	idAt := 12
	if tkhd[0] == 1 {
		idAt = 20
	}
	if len(tkhd) < idAt+4 || len(tkhd) < 8 {
		return t, fmt.Errorf("%w: short tkhd", ErrMalformedMP4)
	}
	t.id = binary.BigEndian.Uint32(tkhd[idAt:])
	// Display size: the last two 16.16 fixed-point fields.
	t.width = int(binary.BigEndian.Uint32(tkhd[len(tkhd)-8:]) >> 16)
	t.height = int(binary.BigEndian.Uint32(tkhd[len(tkhd)-4:]) >> 16)

	mdhd, ok := mp4Child(trak, "mdia", "mdhd")
	if !ok || len(mdhd) < 4 {
		return t, fmt.Errorf("%w: no mdhd", ErrMalformedMP4)
	}
	scaleAt := 12
	if mdhd[0] == 1 {
		scaleAt = 20
	}
	if len(mdhd) < scaleAt+4 {
		return t, fmt.Errorf("%w: short mdhd", ErrMalformedMP4)
	}
	t.timescale = binary.BigEndian.Uint32(mdhd[scaleAt:])
	if hdlr, ok := mp4Child(trak, "mdia", "hdlr"); ok && len(hdlr) >= 12 {
		t.handler = string(hdlr[8:12])
	}

	stsd, ok := mp4Child(trak, "mdia", "minf", "stbl", "stsd")
	if !ok || len(stsd) < 8 {
		return t, fmt.Errorf("%w: no stsd", ErrMalformedMP4)
	}
	entries, err := mp4Boxes(stsd[8:])
	if err != nil || len(entries) == 0 {
		return t, fmt.Errorf("%w: no sample entry", ErrMalformedMP4)
	}
	entry := entries[0]
	switch t.handler {
	case "vide":
		var w, h int
		t.codec, w, h = videoSampleEntryCodec(entry)
		if t.width == 0 || t.height == 0 {
			t.width, t.height = w, h
		}
	case "soun":
		t.codec = audioSampleEntryCodec(entry)
	default:
		t.codec = entry.typ
	}
	return t, nil
}

// Visual sample entry: 8 bytes SampleEntry + 70 bytes VisualSampleEntry.
const visualSampleEntrySize = 78

func videoSampleEntryCodec(entry mp4Box) (codec string, width, height int) {
	if len(entry.data) < visualSampleEntrySize {
		return entry.typ, 0, 0
	}
	width = int(binary.BigEndian.Uint16(entry.data[24:]))
	height = int(binary.BigEndian.Uint16(entry.data[26:]))
	children := entry.data[visualSampleEntrySize:]
	switch entry.typ {
	case "avc1", "avc2", "avc3", "avc4":
		if avcC, ok := mp4Child(children, "avcC"); ok && len(avcC) >= 4 {
			return fmt.Sprintf("%s.%02x%02x%02x", entry.typ, avcC[1], avcC[2], avcC[3]), width, height
		}
	case "hvc1", "hev1":
		if hvcC, ok := mp4Child(children, "hvcC"); ok {
			if codec, ok := hevcCodecString(entry.typ, hvcC); ok {
				return codec, width, height
			}
		}
	case "dvh1", "dvhe", "dva1", "dvav":
		for _, name := range []string{"dvcC", "dvvC", "dvwC"} {
			if conf, ok := mp4Child(children, name); ok && len(conf) >= 4 {
				profile := conf[2] >> 1
				level := (conf[2]&1)<<5 | conf[3]>>3
				return fmt.Sprintf("%s.%02d.%02d", entry.typ, profile, level), width, height
			}
		}
	}
	return entry.typ, width, height
}

// hevcCodecString follows ISO/IEC 14496-15 Annex E.
func hevcCodecString(prefix string, hvcC []byte) (string, bool) {
	if len(hvcC) < 13 {
		return "", false
	}
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('.')
	if space := hvcC[1] >> 6; space > 0 {
		b.WriteByte('A' + space - 1)
	}
	b.WriteString(strconv.Itoa(int(hvcC[1] & 0x1f)))
	// Compatibility flags are written bit-reversed.
	var compat uint32
	flags := binary.BigEndian.Uint32(hvcC[2:])
	for i := range 32 {
		if flags&(1<<(31-i)) != 0 {
			compat |= 1 << i
		}
	}
	fmt.Fprintf(&b, ".%X", compat)
	tier := byte('L')
	if hvcC[1]&0x20 != 0 {
		tier = 'H'
	}
	fmt.Fprintf(&b, ".%c%d", tier, hvcC[12])
	constraints := hvcC[6:12]
	last := len(constraints)
	for last > 0 && constraints[last-1] == 0 {
		last--
	}
	for _, c := range constraints[:last] {
		fmt.Fprintf(&b, ".%02X", c)
	}
	return b.String(), true
}

func audioSampleEntryCodec(entry mp4Box) string {
	// SampleEntry (8) + reserved/version (8) + 12 bytes; QuickTime v1/v2 add more.
	childrenAt := 28
	if len(entry.data) >= 10 {
		switch binary.BigEndian.Uint16(entry.data[8:]) {
		case 1:
			childrenAt += 16
		case 2:
			childrenAt += 36
		}
	}
	switch entry.typ {
	case "mp4a":
		if len(entry.data) >= childrenAt {
			if esds, ok := mp4Child(entry.data[childrenAt:], "esds"); ok {
				if codec, ok := esdsCodecString(esds); ok {
					return codec
				}
			}
		}
		return "mp4a.40.2"
	default:
		// ac-3, ec-3, fLaC, alac and Opus are their own codec strings.
		return entry.typ
	}
}

// esdsCodecString reads the MPEG-4 audio object type from an esds box.
func esdsCodecString(esds []byte) (string, bool) {
	if len(esds) < 4 {
		return "", false
	}
	b := esds[4:]
	tag, body, ok := mp4Descriptor(b)
	if !ok || tag != 0x03 || len(body) < 3 {
		return "", false
	}
	flags := body[2]
	body = body[3:]
	if flags&0x80 != 0 {
		body = body[min(2, len(body)):]
	}
	if flags&0x40 != 0 && len(body) > 0 {
		body = body[min(1+int(body[0]), len(body)):]
	}
	if flags&0x20 != 0 {
		body = body[min(2, len(body)):]
	}
	tag, config, ok := mp4Descriptor(body)
	if !ok || tag != 0x04 || len(config) < 13 {
		return "", false
	}
	switch oti := config[0]; oti {
	case 0x40:
	case 0x69, 0x6b:
		return "mp4a.40.34", true
	default:
		return fmt.Sprintf("mp4a.%02X", oti), true
	}
	tag, dsi, ok := mp4Descriptor(config[13:])
	if !ok || tag != 0x05 || len(dsi) < 1 {
		return "mp4a.40.2", true
	}
	aot := int(dsi[0] >> 3)
	if aot == 31 && len(dsi) >= 2 {
		aot = 32 + (int(dsi[0]&0x07)<<3 | int(dsi[1]>>5))
	}
	return "mp4a.40." + strconv.Itoa(aot), true
}

// mp4Descriptor splits one MPEG-4 descriptor (tag, expandable size, body).
func mp4Descriptor(b []byte) (tag byte, body []byte, ok bool) {
	if len(b) < 2 {
		return 0, nil, false
	}
	tag = b[0]
	size, i := 0, 1
	for ; i < len(b) && i <= 4; i++ {
		size = size<<7 | int(b[i]&0x7f)
		if b[i]&0x80 == 0 {
			i++
			break
		}
	}
	if i+size > len(b) {
		return 0, nil, false
	}
	return tag, b[i : i+size], true
}

func (m mp4Init) track(handler string) (mp4Track, bool) {
	for _, t := range m.tracks {
		if t.handler == handler {
			return t, true
		}
	}
	return mp4Track{}, false
}

// codecs is the CODECS attribute value: video first, then audio.
func (m mp4Init) codecs() string {
	var parts []string
	for _, handler := range []string{"vide", "soun"} {
		if t, ok := m.track(handler); ok && t.codec != "" {
			parts = append(parts, t.codec)
		}
	}
	return strings.Join(parts, ",")
}

// resolution is the RESOLUTION attribute value, "" without video.
func (m mp4Init) resolution() string {
	t, ok := m.track("vide")
	if !ok || t.width <= 0 || t.height <= 0 {
		return ""
	}
	return fmt.Sprintf("%dx%d", t.width, t.height)
}

// mpegtsTime converts a segment's decode times to the 90 kHz clock of
// X-TIMESTAMP-MAP, preferring video. Values wrap at 33 bits like PES PTS.
func (m mp4Init) mpegtsTime(decodeTimes map[uint32]uint64) (uint64, bool) {
	for _, handler := range []string{"vide", "soun"} {
		t, ok := m.track(handler)
		if !ok || t.timescale == 0 {
			continue
		}
		tfdt, ok := decodeTimes[t.id]
		if !ok {
			continue
		}
		scale := uint64(t.timescale)
		ticks := tfdt/scale*mpegtsClock + tfdt%scale*mpegtsClock/scale
		return ticks % (1 << 33), true
	}
	return 0, false
}

// segmentDecodeTimes maps track_ID to baseMediaDecodeTime of the first
// fragment of an fMP4 media segment.
func segmentDecodeTimes(seg []byte) (map[uint32]uint64, error) {
	moof, ok := mp4Child(seg, "moof")
	if !ok {
		return nil, fmt.Errorf("segmentDecodeTimes: %w: no moof", ErrMalformedMP4)
	}
	boxes, err := mp4Boxes(moof)
	if err != nil {
		return nil, fmt.Errorf("segmentDecodeTimes: %w", err)
	}
	times := make(map[uint32]uint64)
	for _, box := range boxes {
		if box.typ != "traf" {
			continue
		}
		tfhd, ok := mp4Child(box.data, "tfhd")
		if !ok || len(tfhd) < 8 {
			continue
		}
		tfdt, ok := mp4Child(box.data, "tfdt")
		if !ok || len(tfdt) < 8 {
			continue
		}
		id := binary.BigEndian.Uint32(tfhd[4:])
		switch {
		case tfdt[0] == 1 && len(tfdt) >= 12:
			times[id] = binary.BigEndian.Uint64(tfdt[4:])
		default:
			times[id] = uint64(binary.BigEndian.Uint32(tfdt[4:]))
		}
	}
	if len(times) == 0 {
		return nil, fmt.Errorf("segmentDecodeTimes: %w: no tfdt", ErrMalformedMP4)
	}
	return times, nil
}

type hlsSegment struct {
	uri      string
	duration float64
}

type hlsMediaPlaylist struct {
	segments       []hlsSegment
	targetDuration float64
	endList        bool
}

// duration is the listed media length in seconds.
func (p hlsMediaPlaylist) duration() float64 {
	var d float64
	for _, s := range p.segments {
		d += s.duration
	}
	return d
}

// parseMediaPlaylist reads segment URIs, EXTINF durations, TARGETDURATION
// and ENDLIST.
func parseMediaPlaylist(data []byte) hlsMediaPlaylist {
	var p hlsMediaPlaylist
	duration := -1.0
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			if d, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
				duration = d
			}
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			if d, err := strconv.ParseFloat(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 64); err == nil {
				p.targetDuration = d
			}
		case line == "#EXT-X-ENDLIST":
			p.endList = true
		case strings.HasPrefix(line, "#"):
		default:
			if duration >= 0 {
				p.segments = append(p.segments, hlsSegment{uri: line, duration: duration})
			}
			duration = -1
		}
	}
	return p
}

// readMediaPlaylist reads a media playlist from disk; a missing file is an
// empty playlist.
func readMediaPlaylist(path string) (hlsMediaPlaylist, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return hlsMediaPlaylist{}, nil
	}
	if err != nil {
		return hlsMediaPlaylist{}, fmt.Errorf("readMediaPlaylist: %w", err)
	}
	return parseMediaPlaylist(data), nil
}

// hlsVariant is the single EXT-X-STREAM-INF of a go2tv master playlist.
type hlsVariant struct {
	uri        string
	codecs     string
	bandwidth  int
	resolution string
}

// subsRendition is a WebVTT EXT-X-MEDIA rendition; lang may be empty.
type subsRendition struct {
	lang string
	name string
}

// masterPlaylist renders a master playlist. FFmpeg omits CODECS for copied
// HEVC/AC-3 and writes an empty subtitle URI, so go2tv writes its own.
func masterPlaylist(v hlsVariant, subs *subsRendition) []byte {
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	if subs != nil {
		b.WriteString(`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME=`)
		b.WriteString(strconv.Quote(subs.name))
		if subs.lang != "" {
			b.WriteString(",LANGUAGE=" + strconv.Quote(subs.lang))
		}
		b.WriteString(`,DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI="` + hlsSubsPlaylist + "\"\n")
	}
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d", max(v.bandwidth, 1))
	if v.codecs != "" {
		b.WriteString(`,CODECS="` + v.codecs + `"`)
	}
	if v.resolution != "" {
		b.WriteString(",RESOLUTION=" + v.resolution)
	}
	if subs != nil {
		b.WriteString(`,SUBTITLES="subs"`)
	}
	b.WriteString("\n" + v.uri + "\n")
	return b.Bytes()
}

// writeMasterPlaylist atomically writes master.m3u8 into dir.
func writeMasterPlaylist(dir string, v hlsVariant, subs *subsRendition) error {
	if err := writeFileAtomic(filepath.Join(dir, hlsMasterName), masterPlaylist(v, subs)); err != nil {
		return fmt.Errorf("writeMasterPlaylist: %w", err)
	}
	return nil
}

// subtitlePlaylist is a VOD playlist with one WebVTT segment for the whole item.
func subtitlePlaylist(duration float64) []byte {
	duration = max(duration, 1)
	return fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:%.3f,\n%s\n#EXT-X-ENDLIST\n",
		int64(duration+0.999), duration, hlsSubsVTT)
}

// withTimestampMap puts X-TIMESTAMP-MAP in the WebVTT header so cue time 0
// lands on the media's first decode time. An existing map is replaced.
func withTimestampMap(vtt []byte, mpegts uint64) []byte {
	text := strings.TrimPrefix(strings.ReplaceAll(string(vtt), "\r\n", "\n"), "\uFEFF")
	mapping := fmt.Sprintf("X-TIMESTAMP-MAP=MPEGTS:%d,LOCAL:00:00:00.000", mpegts)
	header, body, _ := strings.Cut(text, "\n\n")
	lines := strings.Split(header, "\n")
	if !strings.HasPrefix(lines[0], "WEBVTT") {
		return []byte("WEBVTT\n" + mapping + "\n\n" + text)
	}
	out := []string{lines[0], mapping}
	for _, line := range lines[1:] {
		if !strings.HasPrefix(line, "X-TIMESTAMP-MAP=") {
			out = append(out, line)
		}
	}
	return []byte(strings.Join(out, "\n") + "\n\n" + body)
}

// shiftWebVTT moves cues earlier by offset milliseconds, dropping cues that
// end before zero. offset <= 0 returns vtt as-is.
func shiftWebVTT(vtt []byte, offset int64) []byte {
	if offset <= 0 {
		return vtt
	}
	text := strings.ReplaceAll(string(vtt), "\r\n", "\n")
	trailing := strings.HasSuffix(text, "\n")
	blocks := splitWebVTTBlocks(text)
	kept := make([]string, 0, len(blocks))
	for _, block := range blocks {
		// Comments and style blocks may contain text resembling cue timings.
		if isWebVTTMetadataFirstLine(block) {
			kept = append(kept, block)
			continue
		}
		if match := webVTTCueTiming.FindStringSubmatchIndex(block); match != nil {
			start := webVTTMilliseconds(block[match[2]:match[3]]) - offset
			end := webVTTMilliseconds(block[match[4]:match[5]]) - offset
			if end <= 0 {
				continue
			}
			timing := webVTTTimestamp(max(start, 0)) + " --> " + webVTTTimestamp(end) + block[match[6]:match[7]]
			block = block[:match[0]] + timing + block[match[1]:]
		}
		kept = append(kept, block)
	}
	out := strings.Join(kept, "\n\n")
	if trailing && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return []byte(out)
}

// cueSplitMillis is the grid splitWebVTTCues cuts cues on. macOS receivers
// show no cue already running at a seek target, only cues starting at or
// after it (verified live); go2tv seeks to whole receiver seconds (the
// output start is receiver 0).
const cueSplitMillis = 1000

// cueSplitUnknownEnd is the split limit in seconds when the media length is
// unknown (piped input): longer than most films, small enough to bound the
// pieces of a cue running to 99:59:59.
const cueSplitUnknownEnd = 4 * 3600.0

// splitWebVTTCues cuts every cue at multiples of step milliseconds up to
// limit, so a seek to one lands on a cue start; what runs past limit (the
// media end) stays one piece, so a cue to 99:59:59 cannot explode. limit <= 0
// cuts nothing. Header and metadata blocks come first, then the pieces
// ordered by start; piece identifiers stay unique.
func splitWebVTTCues(vtt []byte, step, limit int64) []byte {
	type piece struct {
		start int64
		block string
	}
	var head []string
	var cues []piece
	for _, block := range splitWebVTTBlocks(strings.ReplaceAll(string(vtt), "\r\n", "\n")) {
		match := webVTTCueTiming.FindStringSubmatchIndex(block)
		if match == nil || isWebVTTMetadataFirstLine(block) {
			head = append(head, block)
			continue
		}
		id, settings, payload := strings.TrimSuffix(block[:match[0]], "\n"), block[match[6]:match[7]], block[match[1]:]
		start, end := webVTTMilliseconds(block[match[2]:match[3]]), webVTTMilliseconds(block[match[4]:match[5]])
		if start >= end {
			cues = append(cues, piece{start, block})
			continue
		}
		for n := 1; start < end; n++ {
			cut := end
			if next := (start/step + 1) * step; next <= limit {
				cut = min(next, end)
			}
			var b strings.Builder
			switch {
			case id != "" && n > 1:
				b.WriteString(id + "-" + strconv.Itoa(n) + "\n")
			case id != "":
				b.WriteString(id + "\n")
			}
			b.WriteString(webVTTTimestamp(start) + " --> " + webVTTTimestamp(cut) + settings + payload)
			cues = append(cues, piece{start, b.String()})
			start = cut
		}
	}
	slices.SortStableFunc(cues, func(a, b piece) int { return cmp.Compare(a.start, b.start) })
	out := head
	for _, c := range cues {
		out = append(out, c.block)
	}
	return []byte(strings.Join(out, "\n\n") + "\n")
}

// lastCueEnd is the end of the latest WebVTT cue in seconds.
func lastCueEnd(vtt []byte) float64 {
	var end int64
	for _, m := range webVTTCueTiming.FindAllStringSubmatch(string(vtt), -1) {
		end = max(end, webVTTMilliseconds(m[2]))
	}
	return float64(end) / 1000
}

// writeFileAtomic replaces path so HTTP readers never see a partial file.
func writeFileAtomic(path string, data []byte) error {
	return writeAtomic(path, func(tmp string) error {
		return os.WriteFile(tmp, data, 0o644)
	})
}
