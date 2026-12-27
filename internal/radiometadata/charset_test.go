package radiometadata

import (
	"bytes"
	"io"
	"reflect"
	"testing"
)

// Most raw titles were captured from live stations.
func TestICYTitleCharset(t *testing.T) {
	tt := []struct {
		name    string
		station Station
		raw     string
		want    string
	}{
		{"Greek", Station{URL: "https://radiostreaming.ert.gr/ert-zeppelin"}, "THE KILLERS - HOTEL CALIFORNIA (\xc4\xc9\xc1\xd3\xca\xc5\xd5\xc7)", "THE KILLERS - HOTEL CALIFORNIA (ΔΙΑΣΚΕΥΗ)"},
		{"Greek from an unknown place", Station{}, "THE KILLERS - HOTEL CALIFORNIA (\xc4\xc9\xc1\xd3\xca\xc5\xd5\xc7)", "THE KILLERS - HOTEL CALIFORNIA (ΔΙΑΣΚΕΥΗ)"},
		{"Russian from Israel", Station{URL: "https://station.com/", Country: "IL"}, "\xc8\xf0\xe8\xed\xe0 \xc0\xeb\xeb\xe5\xe3\xf0\xee\xe2\xe0, \xc8\xe3\xee\xf0\xfc \xca\xf0\xf3\xf2\xee\xe9 \x97 \xd3 \xee\xea\xed\xe0", "Ирина Аллегрова, Игорь Крутой — У окна"},
		{"Ukrainian", Station{Country: "UA"}, "\xc2\xb3\xea\xf2\xee\xf0 \xcf\xe0\xe2\xeb\xb3\xea - \xd0\xb3\xe7\xe4\xe2\xff\xed\xb3 \xd1\xe2\xff\xf2\xe0", "Віктор Павлік - Різдвяні Свята"},
		{"Turkish", Station{URL: "http://station.com/", Country: "CY"}, "Can Bonomo - G\xfcne\xfe", "Can Bonomo - Güneş"},
		{"ambiguous letter in Poland", Station{URL: "http://station.com/", Country: "PL"}, "M\xeaka", "Męka"},
		{"ambiguous letter elsewhere", Station{URL: "http://station.com/"}, "M\xeaka", "Mêka"},
		{"Japanese", Station{}, "\x83u\x83\x89\x83\x93\x83f\x83B\x83b\x83V\x83\x85\x82R for PC98", "ブランディッシュ３ for PC98"},
		{"Western", Station{}, "Caf\xe9 \x93Live\x94", "Café “Live”"},
		{"Western word of one letter", Station{}, "Lucio Battisti - Non \xe8 Francesca", "Lucio Battisti - Non è Francesca"},
		{"Western artist in Greece", Station{Country: "GR"}, "Beyonc\xe9 - D\xe9j\xe0 Vu", "Beyoncé - Déjà Vu"},

		{"cut UTF-8", Station{Country: "BY"}, "Смысловые галлюцинации - Розовые о\xd1", "Смысловые галлюцинации - Розовые о"},
		{"damaged UTF-8", Station{Country: "CN"}, "谭咏\xe9\xba?- ? (AsiaFM亚洲粤语)", "谭咏\ufffd?- ? (AsiaFM亚洲粤语)"},

		{"garbled Hebrew", Station{Country: "IL"}, "ðåúðéí ìîåñé÷ä ìãáø", "נותנים למוסיקה לדבר"},
		{"garbled Thai", Station{URL: "http://station.net/", Country: "TH"}, "Only Monday - ·Ø¡¤ÇÒÁ·Ã§¨Ó", "Only Monday - ทุกความทรงจำ"},
		{"garbled Korean", Station{Country: "KR"}, "ÁÁÀº¾¾¾Ñ OLD&NEW-±â»µÇÏ½Ã³×", "좋은씨앗 OLD&NEW-기뻐하시네"},
		{"garbled UTF-8", Station{}, "BeyoncÃ© - DÃ©jÃ\u00a0 Vu", "Beyoncé - Déjà Vu"},

		{"UTF-8", Station{Country: "IL"}, "Mizrahit.Fm - מנגן", "Mizrahit.Fm - מנגן"},
		{"accented UTF-8 capitals", Station{Country: "BG"}, "CÉLINE DION - POUR QUE TU M'AIME ENCORE", "CÉLINE DION - POUR QUE TU M'AIME ENCORE"},
		{"accented UTF-8", Station{Country: "GR"}, "Sigur Rós - Hoppípolla • À Thérèse", "Sigur Rós - Hoppípolla • À Thérèse"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			decoder := newTitleDecoder(tc.station)
			if got := decoder.decode([]byte(tc.raw)); got != tc.want {
				t.Fatalf("title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestICYTitleHTMLReferences(t *testing.T) {
	tt := []struct {
		name string
		raw  string
		want string
	}{
		{"with legacy letters", "Ezerarcok - H\xe9tf&#337;i angyalok", "Ezerarcok - Hétfői angyalok"},
		{"whole words", "&#1513;&#1489;&#1511; &#1505; - &#x5EA;&#x5E4;&#x5D5;&#x5E1;", "שבק ס - תפוס"},
		{"punctuation", "OFENBACH - SET ME FREE (HANGIN&#8217; ON)", "OFENBACH - SET ME FREE (HANGIN’ ON)"},
		{"named", "Simon &amp; Garfunkel - Caf&eacute;", "Simon & Garfunkel - Café"},
		{"invisible characters", "&#65279;&#8238;evil&#10;", "evil"},
		{"plain ampersands", "Drum &reggae - R&B; Rock & Roll", "Drum &reggae - R&B; Rock & Roll"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			reader := NewReader(bytes.NewReader(icyPacket(4, "StreamTitle='"+tc.raw+"';")), 4, Station{Country: "HU"}, func(title string) { got = title })
			if _, err := io.Copy(io.Discard, reader); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("title = %q, want %q", got, tc.want)
			}
		})
	}
}

// A title too short to identify its language follows the stream's earlier ones.
func TestICYShortTitleFollowsStreamCharset(t *testing.T) {
	const ambiguous = "\xe1\xe1\xe4" // Hebrew בבה, or a few Arabic letters
	titles := func(raw ...string) []string {
		var data []byte
		for _, title := range raw {
			data = append(data, icyPacket(4, "StreamTitle='"+title+"';")...)
		}
		var got []string
		reader := NewReader(bytes.NewReader(data), 4, Station{}, func(title string) { got = append(got, title) })
		if _, err := io.Copy(io.Discard, reader); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := titles(ambiguous); reflect.DeepEqual(got, []string{"בבה"}) {
		t.Fatal("title is not ambiguous on its own")
	}
	got := titles("\xf0\xe5\xfa\xf0\xe9\xed \xec\xee\xe5\xf1\xe9\xf7\xe4 \xec\xe3\xe1\xf8", ambiguous)
	if want := []string{"נותנים למוסיקה לדבר", "בבה"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("titles = %q, want %q", got, want)
	}
}
