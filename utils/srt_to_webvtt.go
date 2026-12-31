package utils

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const srtTimePattern = `(?:(\d{1,9}):)?(\d{1,2}):(\d{1,2})(?:[,.](\d+))?`

// srtCueTiming also matches loosely written times: short fields, a missing hour
// or fraction, a dot for the comma, and any or no space around the arrow.
var srtCueTiming = regexp.MustCompile(`^\s*` + srtTimePattern + `\s*-->\s*` + srtTimePattern + `(\D.*)?$`)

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
			line = srtToWebVTTTime(m[1:5]) + " --> " + srtToWebVTTTime(m[5:9]) + m[9]
		}

		buf.WriteString(line)
		buf.WriteString("\n")
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read srt: %w", err)
	}

	return buf.Bytes(), nil
}

// srtToWebVTTTime formats the hour, minute, second and fraction of an SRT time.
// The fraction is decimal, so "5" is half a second.
func srtToWebVTTTime(fields []string) string {
	milliseconds := (fields[3] + "000")[:3]
	return webVTTTimestamp(webVTTMilliseconds(strings.Join(fields[:3], ":") + "." + milliseconds))
}
