package utils

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/saintfish/chardet"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
)

// legacyCharsets are the chardet results that make sense for captions. chardet
// returns equally likely ones in random order, so the first one here wins.
var legacyCharsets = []string{
	"windows-1252", "ISO-8859-1", "windows-1250", "ISO-8859-2", "windows-1251", "GB-18030", "Shift_JIS", "EUC-KR", "Big5", "EUC-JP",
	"windows-1254", "ISO-8859-9", "windows-1253", "ISO-8859-7", "windows-1255", "ISO-8859-8", "ISO-8859-8-I",
	"windows-1256", "ISO-8859-6", "KOI8-R", "ISO-8859-5", "ISO-2022-JP",
}

func detectLegacyEncoding(data []byte) (encoding.Encoding, error) {
	text := captionText(data)
	// Without a result the text is very short, and most likely Western.
	results, _ := chardet.NewTextDetector().DetectAll(text)
	charset, bestScore := "windows-1252", -1
	for _, name := range legacyCharsets {
		i := slices.IndexFunc(results, func(r chardet.Result) bool { return r.Charset == name })
		if i < 0 {
			continue
		}
		score := results[i].Confidence
		if e, err := legacyEncoding(name, data); err == nil && canDecode(e, text) {
			score += 100
		}
		if score > bestScore {
			charset, bestScore = name, score
		}
	}
	switch charset {
	case "windows-1252", "ISO-8859-1", "windows-1250", "ISO-8859-2", "windows-1254", "ISO-8859-9":
		return detectLatinEncoding(text, data), nil
	}
	e, err := legacyEncoding(charset, data)
	if err != nil {
		return nil, fmt.Errorf("unsupported caption charset %q: %w", charset, err)
	}
	return e, nil
}

// legacyEncoding returns the encoding for a chardet name. chardet looks at the
// first 8 KB only and says ISO if no byte there is special to Windows.
func legacyEncoding(name string, data []byte) (encoding.Encoding, error) {
	switch name {
	case "GB-18030":
		name = "GB18030"
	case "ISO-8859-7":
		// 0xB6 is Ά there, and the rare ¶ in windows-1253.
		if hasWindowsBytes(data) || bytes.IndexByte(data, 0xb6) < 0 {
			return charmap.Windows1253, nil
		}
	case "ISO-8859-8", "ISO-8859-8-I":
		return charmap.Windows1255, nil
	}
	return htmlindex.Get(name)
}

func hasWindowsBytes(data []byte) bool {
	return slices.ContainsFunc(data, func(b byte) bool { return b >= 0x80 && b <= 0x9f })
}

// canDecode reports whether at most a few characters are damaged.
func canDecode(e encoding.Encoding, text []byte) bool {
	decoded, err := e.NewDecoder().Bytes(text)
	return err == nil && bytes.Count(decoded, []byte("\uFFFD"))*50 <= len(text)
}

// latinAlphabets has the letters beyond ASCII and some common words of each
// language. chardet has one name for the Western and Central European charsets
// and does not know the Baltic one.
var latinAlphabets = []struct {
	letters, words string
	charmaps       []*charmap.Charmap
}{
	{"éèêëïîôöçñàáâãåæøäüíóú£©®½¼¾¶§¦¬¡¿", "the you to and of it is that in we what me this not he she for on my be do have are your", western},
	{"äöüß", "ich das ist nicht und sie du wir die der es", western},
	{"àâæçéèêëîïôœùûüÿ", "je vous que pas le la est un et tu il de les on ne", western},
	{"áéíñóúü¡¿ªº", "que no de la el es en un lo me se los y por una te con", western},
	{"ñçü¡¿", "eta da ez bat du zer hau zu dut ni dira nire", western},
	{"àèéìíîòóùú", "non che di la il un per sono mi ho si ti lo una", western},
	{"àáâãçéêíóôõúü", "que o de a eu um se me os da uma do isso com para", western},
	{"àçèéíïòóúü·", "que no de la el en un a i per amb ho una", western},
	{"áàäéèêëíïóôöúü", "ik je het de dat is een niet en van we wat", western},
	{"åäöéæøóü", "jag det du inte en jeg er ikke og en til den hva mitt ei se on ja", western},
	{"áæðéíóöúýþ", "og er ekki hann sem en var eru ekkert", western},
	{"ąćęłńóśźż", "nie to w na jest co i do z jak tak ale mnie", centralEuropean},
	{"áčďéěíňóřšťúůýž", "je to se na ne co jsem jsi si tak v by a za jak", centralEuropean},
	{"áäčďéíĺľňóôŕšťúýž", "je to sa na nie si som v a ako tak do by z", centralEuropean},
	{"áéíóöőúüű", "a az nem hogy egy ez van meg de is el mi itt", centralEuropean},
	{"ăâîşţ", "nu o de ce la un e cu am mai ai pe pentru din", centralEuropean},
	{"čćđšž", "je da ne u se to na sam si za i bi mi in kaj ni sem", centralEuropean},
	{"ąčęėįšųūž", "ir ne kad tai tu su mes yra jis bet ar", baltic},
	{"āčēģīķļņšūž", "un ir es tu ka nav to kas ar vai bet", baltic},
	{"äõöüšž", "ma ei on ja see sa et ta kui mis", baltic},
	{"çğıİöşüâî", "bir bu ne ve de mi ben sen evet var", []*charmap.Charmap{charmap.Windows1254}},
}

var (
	western         = []*charmap.Charmap{charmap.Windows1252}
	centralEuropean = []*charmap.Charmap{charmap.Windows1250, charmap.ISO8859_2}
	baltic          = []*charmap.Charmap{charmap.Windows1257}
)

// detectLatinEncoding picks the alphabet with the fewest unknown characters for
// the number of common words. Unknown ones count double, but names and signs
// from another language must not outweigh a whole file of common words.
func detectLatinEncoding(text, data []byte) encoding.Encoding {
	var counts [256]int
	for _, b := range data {
		counts[b]++
	}
	words := make(map[string]int)
	for _, word := range bytes.FieldsFunc(bytes.ToLower(text), func(r rune) bool { return r < 'a' }) {
		words[string(word)]++
	}
	best, bestScore := charmap.Windows1252, math.MinInt
	for _, alphabet := range latinAlphabets {
		known := alphabet.letters + strings.ToUpper(alphabet.letters) + "\u00a0‚„…‘’“”‹›«»–—•°"
		common := 0
		for word := range strings.FieldsSeq(alphabet.words) {
			common += words[word]
		}
		for _, table := range alphabet.charmaps {
			unknown := 0
			for b := 0x80; b <= 0xff; b++ {
				if counts[b] > 0 && !strings.ContainsRune(known, table.DecodeByte(byte(b))) {
					unknown += counts[b]
				}
			}
			if score := common - 2*unknown; score > bestScore {
				best, bestScore = table, score
			}
		}
	}
	return best
}

var captionTag = regexp.MustCompile(`<[^<>\n]*>|\{\\[^{}\n]*\}|\\[Nnh]`)

// captionText returns the text of the cues. The rest of an SRT or ASS file is
// mostly ASCII and can overwhelm charset detection.
func captionText(data []byte) []byte {
	var srt, ass bytes.Buffer
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if prefix, fields, ok := bytes.Cut(line, []byte{':'}); ok && bytes.EqualFold(prefix, []byte("Dialogue")) {
			if values := bytes.SplitN(fields, []byte{','}, 10); len(values) == 10 {
				ass.Write(values[9])
				ass.WriteByte('\n')
			}
			continue
		}
		if len(bytes.Trim(line, "0123456789")) == 0 || bytes.Contains(line, []byte("-->")) {
			continue
		}
		srt.Write(line)
		srt.WriteByte('\n')
	}
	text := srt.Bytes()
	if ass.Len() > 0 {
		text = ass.Bytes()
	}
	if len(text) == 0 {
		text = data
	}
	return captionTag.ReplaceAll(text, []byte{' '})
}
