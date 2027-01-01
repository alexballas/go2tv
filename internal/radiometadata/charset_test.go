package radiometadata

import (
	"bytes"
	"io"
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
		{"Western symbols", Station{}, "Lou Bega - Mambo N\xba 5 (\xa3100 Mix)", "Lou Bega - Mambo Nº 5 (£100 Mix)"},
		{"German capitals", Station{}, "FU\xdfBALL", "FUßBALL"},
		{"lone symbol on a US station", Station{Country: "US"}, "50\xa2", "50¢"},
		{"lone symbol on a German station", Station{Country: "DE"}, "\xb5-Ziq", "µ-Ziq"},
		{"Danish letters on a US station", Station{Country: "US"}, "\xc6\xd8\xc5", "ÆØÅ"},
		{"Swedish letters on a German station", Station{Country: "DE"}, "\xc5\xc4\xd6", "ÅÄÖ"},
		{"Western word of one letter in Russia", Station{Country: "RU"}, "\xd4 Canada", "Ô Canada"},
		{"Western last word of one letter in Russia", Station{Country: "RU"}, "Eros Ramazzotti - Dove c'\xe8", "Eros Ramazzotti - Dove c'è"},
		{"Russian and between Latin names", Station{Country: "RU"}, "Timati \xe8 Natan", "Timati и Natan"},
		{"Arabic and between Latin names", Station{Country: "EG"}, "Amr Diab \xe6 Nancy Ajram", "Amr Diab و Nancy Ajram"},
		{"Slovak last letter on a US station", Station{Country: "US"}, "Tina - Obe\x9d", "Tina - Obeť"},
		{"Romanian letter from an unknown place", Station{}, "Ie\xbaire", "Ieşire"},
		{"Turkish letter from an unknown place", Station{}, "S\xfdla", "Sıla"},
		{"Polish letter inside a word from an unknown place", Station{}, "Mg\xb3a", "Mgła"},
		{"Western artist in Greece", Station{Country: "GR"}, "Beyonc\xe9 - D\xe9j\xe0 Vu", "Beyoncé - Déjà Vu"},

		{"cut UTF-8", Station{Country: "BY"}, "Смысловые галлюцинации - Розовые о\xd1", "Смысловые галлюцинации - Розовые о"},
		{"damaged UTF-8", Station{Country: "CN"}, "谭咏\xe9\xba?- ? (AsiaFM亚洲粤语)", "谭咏\ufffd?- ? (AsiaFM亚洲粤语)"},

		{"garbled Hebrew", Station{Country: "IL"}, "ðåúðéí ìîåñé÷ä ìãáø", "נותנים למוסיקה לדבר"},
		{"garbled Thai", Station{URL: "http://station.net/", Country: "TH"}, "Only Monday - ·Ø¡¤ÇÒÁ·Ã§¨Ó", "Only Monday - ทุกความทรงจำ"},
		{"garbled Korean", Station{Country: "KR"}, "ÁÁÀº¾¾¾Ñ OLD&NEW-±â»µÇÏ½Ã³×", "좋은씨앗 OLD&NEW-기뻐하시네"},
		{"garbled UTF-8", Station{}, "BeyoncÃ© - DÃ©jÃ\u00a0 Vu", "Beyoncé - Déjà Vu"},
		{"garbled UTF-8 with one accent", Station{}, "Thomas MÃ¼ller", "Thomas Müller"},

		{"garbled UTF-8 capitals", Station{}, "BJÃ–RK", "BJÖRK"},
		{"garbled UTF-8 initial", Station{}, "Ã…sa - Jailer", "Åsa - Jailer"},
		{"garbled Polish initial", Station{Country: "PL"}, "£ukasz Zagrobelny", "Łukasz Zagrobelny"},

		{"UTF-8", Station{Country: "IL"}, "Mizrahit.Fm - מנגן", "Mizrahit.Fm - מנגן"},
		{"accented UTF-8 capitals", Station{Country: "BG"}, "CÉLINE DION - POUR QUE TU M'AIME ENCORE", "CÉLINE DION - POUR QUE TU M'AIME ENCORE"},
		// The bytes of "É’", "É\u00a0" and "Ã…" in Windows-1252 are valid UTF-8 too.
		{"UTF-8 accent before apostrophe", Station{}, "BEYONCÉ’S GREATEST HITS", "BEYONCÉ’S GREATEST HITS"},
		{"UTF-8 accent before space", Station{Country: "FR"}, "LIBERTÉ\u00a0!", "LIBERTÉ\u00a0!"},
		{"UTF-8 accent before ellipsis", Station{Country: "PT"}, "AMANHÃ…", "AMANHÃ…"},
		{"UTF-8 symbols in Romania", Station{Country: "RO"}, "Nº 1", "Nº 1"},
		{"UTF-8 symbols in Poland", Station{Country: "PL"}, "£100", "£100"},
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
		{"plain ampersands", "Drum &reggae; Bass &reggae - R&B; Rock & Roll", "Drum &reggae; Bass &reggae - R&B; Rock & Roll"},
		{"line break", "Κομματι της ζωης μου\r\nΑπεργης Νικος", "Κομματι της ζωης μου Απεργης Νικος"},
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

// A title too short to identify its language follows the stream's earlier ones,
// which must not cost the station the titles it reads correctly.
func TestICYTitleFollowsStreamLanguage(t *testing.T) {
	const (
		hebrew    = "\xf0\xe5\xfa\xf0\xe9\xed \xec\xee\xe5\xf1\xe9\xf7\xe4 \xec\xe3\xe1\xf8"
		hungarian = "Omega - Gy\xf6ngyhaj\xfa l\xe1ny \xf5r\xfclt"
		croatian  = "Oliver - \xc8uvaj moj \x9eivot, \x9ae\xe6er"
		romanian  = "Fuego - \xcemi c\xe2nt\xe3 cucu-n cetate \xbai \xfeara"
		russian   = "\xc8\xf0\xe8\xed\xe0 \xc0\xeb\xeb\xe5\xe3\xf0\xee\xe2\xe0"
	)
	tt := []struct {
		name    string
		country string
		earlier string
		raw     string
		alone   string
		want    string
	}{
		{"unknown country", "", hebrew, "\xe1\xe1\xe4", "للن", "בבה"},
		{"foreign language", "IL", russian, "\xf1\xed\xe5\xe3", "סםוד", "снег"},
		{"language with two charsets", "", romanian, "Cas\xe3", "Casã", "Casă"},
		{"Western title on a Western station", "IT", croatian, "Non \xe8 detto", "Non è detto", "Non è detto"},
		{"Western title on a local station", "HU", hungarian, "Pi\xf9 bella cosa", "Più bella cosa", "Più bella cosa"},
		{"local title after a Western one", "HU", "Beyonc\xe9 - D\xe9j\xe0 Vu", hungarian, "Omega - Gyöngyhajú lány őrült", "Omega - Gyöngyhajú lány őrült"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			last := func(raw ...string) string {
				var data []byte
				for _, title := range raw {
					data = append(data, icyPacket(4, "StreamTitle='"+title+"';")...)
				}
				var got string
				reader := NewReader(bytes.NewReader(data), 4, Station{Country: tc.country}, func(title string) { got = title })
				if _, err := io.Copy(io.Discard, reader); err != nil {
					t.Fatal(err)
				}
				return got
			}
			if got := last(tc.raw); got != tc.alone {
				t.Fatalf("title alone = %q, want %q", got, tc.alone)
			}
			if got := last(tc.earlier, tc.raw); got != tc.want {
				t.Fatalf("title after %q = %q, want %q", tc.earlier, got, tc.want)
			}
		})
	}
}
