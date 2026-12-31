package utils

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const srtTimePattern = `(-?)(?:(\d{1,9}):\s*)?(\d{1,2}):\s*(\d{1,2})(?:[,.]\s*(\d+))?`

// srtCueTiming also matches loosely written times: short fields, a missing hour
// or fraction, a dot for the comma, any or no space around the arrow, space in a
// time, and times before the start.
var srtCueTiming = regexp.MustCompile(`^\s*` + srtTimePattern + `\s*-->\s*` + srtTimePattern + `(\D.*)?$`)

// srtCueNumber matches what FFmpeg takes for a cue number: any line that begins
// with one, such as "1.", also after a second byte order mark.
var srtCueNumber = regexp.MustCompile(`^[\s\x{feff}]*\d+`)

// ConvertSRTtoWebVTT converts an SRT subtitle file to WebVTT format.
// Returns the WebVTT content as bytes.
func ConvertSRTtoWebVTT(srtPath string) ([]byte, error) {
	file, err := os.Open(srtPath)
	if err != nil {
		return nil, fmt.Errorf("open srt: %w", err)
	}
	defer file.Close()

	return ConvertSRTReaderToWebVTT(file)
}

// ConvertSRTReaderToWebVTT converts SRT content from a reader to WebVTT.
func ConvertSRTReaderToWebVTT(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read srt: %w", err)
	}
	// WebVTT is always UTF-8. An unknown charset keeps its bytes.
	if decoded, err := decodeSubtitleCharset(data); err == nil {
		data = decoded
	}

	var buf bytes.Buffer

	// WebVTT header
	buf.WriteString("WEBVTT\n\n")

	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		// SRT treats whitespace-only lines as cue separators; WebVTT doesn't.
		if strings.TrimSpace(line) == "" {
			line = ""
		}

		// Convert time format: 00:00:01,234 --> 00:00:04,567
		// To WebVTT format: 00:00:01.234 --> 00:00:04.567
		if m := srtCueTiming.FindStringSubmatch(line); m != nil {
			line = webVTTTimestamp(srtMilliseconds(m[1:6])) + " --> " + webVTTTimestamp(srtMilliseconds(m[6:11])) + m[11]
		}

		buf.WriteString(line)
		buf.WriteString("\n")
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read srt: %w", err)
	}

	return buf.Bytes(), nil
}

// srtMilliseconds reads the sign, hour, minute, second and fraction of an SRT
// time. The fraction is decimal, so "5" is half a second. A time before the
// start becomes the start.
func srtMilliseconds(fields []string) int64 {
	if fields[0] != "" {
		return 0
	}
	milliseconds := (fields[4] + "000")[:3]
	return webVTTMilliseconds(strings.Join(fields[1:4], ":") + "." + milliseconds)
}

// strictSRT writes SRT captions the way FFmpeg reads them. It refuses files that
// do not begin with a cue number and a strictly written time, takes the "5" of a
// short fraction for milliseconds, and without cue numbers takes caption lines
// that begin with a number for them. Text before the first cue is dropped.
// Another format under the same name, such as WebVTT, stays as it is.
func strictSRT(data []byte) []byte {
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("WEBVTT")) {
		return data
	}
	if !bytes.Contains(data, []byte("\n")) { // old Mac line ends
		data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
	}
	var out bytes.Buffer
	var before string // the last line with text
	cues, numbered := 0, false
	for line := range strings.Lines(string(data)) {
		text, newline := strings.CutSuffix(line, "\n")
		m := srtCueTiming.FindStringSubmatch(text)
		// FFmpeg may read a first time that srtCueTiming does not know.
		if m == nil && (cues > 0 || !strings.Contains(text, "-->")) {
			if strings.TrimSpace(text) != "" {
				before = line
			}
			out.WriteString(line)
			continue
		}
		if cues++; cues == 1 {
			out.Reset()
			if numbered = srtCueNumber.MatchString(before); numbered {
				out.WriteString(before)
			}
		}
		// Only the first number may be missing.
		if !numbered && strings.TrimSpace(before) != strconv.Itoa(cues) {
			fmt.Fprintf(&out, "\n%d\n", cues)
		}
		if m != nil {
			line = srtTime(srtMilliseconds(m[1:6])) + " --> " + srtTime(srtMilliseconds(m[6:11])) + m[11]
			if newline {
				line += "\n"
			}
		}
		out.WriteString(line)
	}
	return out.Bytes()
}
