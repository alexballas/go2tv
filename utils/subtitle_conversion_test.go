package utils

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	textunicode "golang.org/x/text/encoding/unicode"
)

func assConversionScript(dialogues ...string) string {
	return `[Script Info]
ScriptType: v4.00+
[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Arial,24,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1
[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
` + strings.Join(dialogues, "\n") + "\n"
}

func requireFFmpeg(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	return path
}

type notifyingPipeReader struct {
	*io.PipeReader
	started chan struct{}
}

func (r *notifyingPipeReader) Read(p []byte) (int, error) {
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	return r.PipeReader.Read(p)
}

func TestASSConversionPreservesLegacyAndUTF16Text(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	tests := []struct {
		name   string
		text   string
		encode func([]byte) ([]byte, error)
	}{
		{
			name: "short Windows-1252 cue",
			text: "Café",
			encode: func(data []byte) ([]byte, error) {
				return charmap.Windows1252.NewEncoder().Bytes(data)
			},
		},
		{
			name: "Windows-1252",
			text: "Café crème, déjà vu — très bientôt à Noël",
			encode: func(data []byte) ([]byte, error) {
				return charmap.Windows1252.NewEncoder().Bytes(data)
			},
		},
		{
			name: "Windows-1251",
			text: "Привет, как дела? Сегодня прекрасный день в городе",
			encode: func(data []byte) ([]byte, error) {
				return charmap.Windows1251.NewEncoder().Bytes(data)
			},
		},
		{
			name: "GBK",
			text: "你好，今天怎么样？我不知道该怎么办，这是一个很好的问题。",
			encode: func(data []byte) ([]byte, error) {
				return simplifiedchinese.GBK.NewEncoder().Bytes(data)
			},
		},
		{
			name: "UTF-16 LE BOM",
			text: "こんにちは世界",
			encode: func(data []byte) ([]byte, error) {
				return textunicode.UTF16(textunicode.LittleEndian, textunicode.UseBOM).NewEncoder().Bytes(data)
			},
		},
		{
			name: "UTF-16 BE without BOM",
			text: "Γεια σου κόσμε",
			encode: func(data []byte) ([]byte, error) {
				return textunicode.UTF16(textunicode.BigEndian, textunicode.IgnoreBOM).NewEncoder().Bytes(data)
			},
		},
		{
			name: "UTF-16 LE without BOM and ASCII text",
			text: "Only ASCII text",
			encode: func(data []byte) ([]byte, error) {
				return textunicode.UTF16(textunicode.LittleEndian, textunicode.IgnoreBOM).NewEncoder().Bytes(data)
			},
		},
		{
			name: "UTF-8 BOM",
			text: "São Paulo",
			encode: func(data []byte) ([]byte, error) {
				return append([]byte{0xef, 0xbb, 0xbf}, data...), nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			script := assConversionScript("Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,," + tc.text)
			encoded, err := tc.encode([]byte(script))
			if err != nil {
				t.Fatal(err)
			}
			got, err := SubtitlesReaderForPlayback(bytes.NewReader(encoded), ".ass", 0, ffmpeg)
			if err != nil {
				t.Fatal(err)
			}
			// ASS→SRT intermediate: FFmpeg may emit hours and <font> wrappers.
			if !bytes.Contains(got, []byte(tc.text)) || !bytes.Contains(got, []byte("00:00:01.000 --> 00:00:02.000")) {
				t.Fatalf("decoded cue or timing missing: %s", got)
			}
		})
	}
}

func TestSRTToWebVTTDecodesLegacyCharsets(t *testing.T) {
	tt := []struct {
		name, text, want string
		encode           func([]byte) ([]byte, error)
	}{
		{
			name:   "Windows-1252",
			text:   "Où est-il allé ? Ça va très bien.",
			encode: charmap.Windows1252.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1252 English with a few other characters",
			text:   "That'll be £20, Señor.\nWhat do you want me to do with it?\n© 2009",
			encode: charmap.Windows1252.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1252 Italian with a few foreign names",
			text:   strings.Repeat("Non so che cosa è, ma non è per me. Perché lo fai così?\nPuò essere più di un giorno.\n", 20) + "Miloš, Žan e Márquez sono lì.",
			encode: charmap.Windows1252.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1250",
			text:   "Cześć, jak się masz? Nie wiem, co się dzieje w tym mieście.",
			encode: charmap.Windows1250.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1251",
			text:   "Привет, как дела? Сегодня прекрасный день в городе",
			encode: charmap.Windows1251.NewEncoder().Bytes,
		},
		{
			name:   "GBK",
			text:   "你好，今天怎么样？我不知道该怎么办，这是一个很好的问题。",
			encode: simplifiedchinese.GBK.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1251 with tags",
			text:   `<font color="#ffffff">Привет, как дела?</font>`,
			encode: charmap.Windows1251.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1250 single cue",
			text:   "Są tu wszyscy. Idą do domu, bo mają dużo pracy",
			encode: charmap.Windows1250.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1250 with a late dash",
			text:   strings.Repeat("Nem tudom, hogy hol van az erdő.\n", 400) + "– Itt van",
			encode: charmap.Windows1250.NewEncoder().Bytes,
		},
		{
			name:   "ISO-8859-2",
			text:   "Řekni mi, kde jsi byl. Už je příliš pozdě, musíš jít.",
			encode: charmap.ISO8859_2.NewEncoder().Bytes,
		},
		{
			name:   "Windows-1257",
			text:   "Aš nežinau, kur jis yra. Ką tu čia veiki?",
			encode: charmap.Windows1257.NewEncoder().Bytes,
		},
		{
			name:   "ISO-2022-JP",
			text:   "日本語の字幕です。こんにちは。",
			encode: japanese.ISO2022JP.NewEncoder().Bytes,
		},
		{
			name:   "UTF-16 LE BOM",
			text:   "こんにちは世界",
			encode: textunicode.UTF16(textunicode.LittleEndian, textunicode.UseBOM).NewEncoder().Bytes,
		},
		{
			name: "UTF-8 BOM with a damaged character",
			text: "Здравей",
			want: "\uFFFDдравей",
			encode: func(data []byte) ([]byte, error) {
				return append([]byte("\uFEFF"), bytes.Replace(data, []byte("З"), []byte{0xd0}, 1)...), nil
			},
		},
		{
			name: "UTF-8 with a damaged character",
			text: "Сегодня прекрасный день в городе",
			want: "\uFFFDегодня прекрасный день в городе",
			encode: func(data []byte) ([]byte, error) {
				return bytes.Replace(data, []byte("С"), []byte{0xd0}, 1), nil
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := tc.encode([]byte("1\n00:00:01,000 --> 00:00:02,000\n" + tc.text + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := SubtitlesReaderForPlayback(bytes.NewReader(encoded), ".srt", 0)
			if err != nil {
				t.Fatal(err)
			}
			text := tc.want
			if text == "" {
				text = tc.text
			}
			if want := "WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\n" + text + "\n"; string(got) != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestSRTToWebVTTLooseTimes(t *testing.T) {
	tt := []struct {
		name   string
		timing string
		seek   int
		want   string // Empty when the cue ended before the seek.
	}{
		{name: "one-digit hour", timing: "0:00:01,234 --> 0:00:04,567", want: "00:00:01.234 --> 00:00:04.567"},
		{name: "one-digit hour before seek", timing: "0:00:01,234 --> 0:00:04,567", seek: 5},
		{name: "one and two-digit hours after seek", timing: "9:59:59,000 --> 10:00:01,000", seek: 5, want: "09:59:54.000 --> 09:59:56.000"},
		{name: "three-digit hours", timing: "100:00:01,000 --> 100:00:02,000", want: "100:00:01.000 --> 100:00:02.000"},
		{name: "no space around arrow", timing: "00:00:10,000-->00:00:12,000", want: "00:00:10.000 --> 00:00:12.000"},
		{name: "no space around arrow after seek", timing: "00:00:10,000-->00:00:12,000", seek: 5, want: "00:00:05.000 --> 00:00:07.000"},
		{name: "tabs around arrow", timing: "00:00:10,000\t-->\t00:00:12,000", want: "00:00:10.000 --> 00:00:12.000"},
		{name: "indented after seek", timing: "  00:00:10,000 --> 00:00:12,000", seek: 5, want: "00:00:05.000 --> 00:00:07.000"},
		{name: "short fraction", timing: "0:00:10,50 --> 0:00:12,5", want: "00:00:10.500 --> 00:00:12.500"},
		{name: "microseconds", timing: "0:00:10.123456 --> 0:00:12.654321", want: "00:00:10.123 --> 00:00:12.654"},
		{name: "no fraction", timing: "0:00:10 --> 0:00:12", want: "00:00:10.000 --> 00:00:12.000"},
		{name: "one-digit minutes and seconds", timing: "0:0:1,234 --> 0:1:4,567", want: "00:00:01.234 --> 00:01:04.567"},
		{name: "no hours", timing: "01:10,500 --> 01:12,000", want: "00:01:10.500 --> 00:01:12.000"},
		{name: "60 seconds", timing: "00:00:59,000 --> 00:00:60,000", want: "00:00:59.000 --> 00:01:00.000"},
		{name: "space after the comma", timing: "00:00:10, 500 --> 00:00:12, 500", want: "00:00:10.500 --> 00:00:12.500"},
		{name: "starts before the video", timing: "-00:00:01,000 --> 00:00:02,000", want: "00:00:00.000 --> 00:00:02.000"},
		{name: "position after times", timing: "0:00:10,50-->0:00:12,50 X1:100 X2:200", want: "00:00:10.500 --> 00:00:12.500 X1:100 X2:200"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SubtitlesReaderForPlayback(strings.NewReader("1\n"+tc.timing+"\ntext\n"), ".srt", tc.seek)
			if err != nil {
				t.Fatal(err)
			}
			var timing string
			for line := range strings.Lines(string(got)) {
				if strings.Contains(line, "-->") {
					timing = strings.TrimSuffix(line, "\n")
				}
			}
			if timing != tc.want {
				t.Fatalf("got timing %q, want %q", timing, tc.want)
			}
		})
	}
}

// Captions are converted again after a seek, so ties must not change them.
func TestShortLegacySRTAlwaysDecodesTheSame(t *testing.T) {
	encoded, err := simplifiedchinese.GBK.NewEncoder().String("1\n00:00:01,000 --> 00:00:02,000\n你好，谢谢你。\n")
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		got, err := SubtitlesReaderForPlayback(strings.NewReader(encoded), ".srt", 0)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(got, []byte("你好，谢谢你。")) {
			t.Fatalf("got %q", got)
		}
	}
}

func TestASSConversionOmitsDrawingsAndKeepsText(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	script := assConversionScript(
		`Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,{\p1}m 0 0 l 100 100{\p0}`,
		`Dialogue: 0,0:00:03.00,0:00:04.00,Default,,0,0,0,,Before {\p1}m 0 0 l 100 100{\p0}after, with comma`,
		`Dialogue: 0,0:00:05.00,0:00:06.00,Default,,0,0,0,,{\pos(10,20)\pbo5}Plain text`,
	)
	got, err := SubtitlesReaderForPlayback(strings.NewReader(script), ".ass", 3, ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"00:00:00.000 --> 00:00:01.000", "Before after, with comma", "Plain text"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("%q missing: %s", want, got)
		}
	}
	if strings.Contains(string(got), "m 0 0") || strings.Contains(string(got), "00:00:01.000 --> 00:00:02.000") {
		t.Fatalf("drawing-only cue or coordinates leaked: %s", got)
	}

	srt, err := ConvertASSReaderToSRT(context.Background(), strings.NewReader(script), ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(srt, []byte("Before after, with comma")) || bytes.Contains(srt, []byte("m 0 0")) {
		t.Fatalf("SRT drawing removal failed: %s", srt)
	}
}

func TestASSConversionCancellationClosesSource(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pipeReader, writer := io.Pipe()
	reader := &notifyingPipeReader{PipeReader: pipeReader, started: make(chan struct{})}
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		_, err := SubtitlesReaderForPlaybackContext(ctx, reader, ".ass", 0)
		done <- err
	}()
	select {
	case <-reader.started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("subtitle read did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subtitle read stayed blocked after cancellation")
	}
}
