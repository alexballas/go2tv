package radiometadata

import (
	"cmp"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	unicodeenc "golang.org/x/text/encoding/unicode"
)

// ICY titles carry no charset, and a title is too short for general-purpose
// detectors. titleDecoder decodes it as every plausible language instead and
// keeps the cheapest reading, where costs approximate bits of information:
// common letters are cheap; rare letters, stray symbols and words that mix
// scripts or letter case are expensive.

// Costs in bits.
const (
	costForeign  = 14.0 // letter or symbol the language does not use
	costInvalid  = 25.0 // undefined byte or control character
	costPunct    = 8.0  // punctuation or symbol common in any language
	costGlued    = 8.0  // symbol inside a word
	costMixed    = 10.0 // Latin and non-Latin letters in one word
	costSwitch   = 3.0  // non-Latin word next to a Latin one
	costCase     = 5.0  // case change inside a word
	costAdjacent = 3.0  // neighboring accented Latin letters
	costEveryday = 12.5 // ideograph in the everyday set of its charset
	costRare     = 18.0 // any other ideograph

	costOther     = 4.0  // non-Western language
	costOtherWest = 8.0  // Latin-script language that is not Western
	costElsewhere = 4.0  // language not spoken where the station is
	costOldCode   = 6.0  // charset seldom used for the language
	costRepair    = 12.0 // title was garbled before the station sent it
	costRepairUTF = 9.0  // same, but the garbled text was UTF-8
	leadKnown     = 8.0  // lead over other charsets that settles the language
)

type language struct {
	// first is the cost of the first letter, step the increase per letter.
	first, step float64
	// letters lists lowercase non-ASCII letters, most frequent first.
	letters string
	// regions lists countries, by code or top-level domain, where it is common.
	regions  string
	charsets []encoding.Encoding
	// everyday bounds the lead bytes of a multi-byte charset's common
	// ideographs. Other languages leave it empty.
	everyday [2]byte
}

var (
	western         = []encoding.Encoding{charmap.Windows1252}
	centralEuropean = []encoding.Encoding{charmap.Windows1250, charmap.ISO8859_2}
	baltic          = []encoding.Encoding{charmap.Windows1257}
	cyrillic        = []encoding.Encoding{charmap.Windows1251, charmap.KOI8U}
	arabic          = []encoding.Encoding{charmap.Windows1256}
)

// languages starts with the Western default.
var languages = []*language{
	{first: 6, step: 0.15, letters: "éäøáíöóåãçüèúàæñêïëßôâõìîòù", regions: "ad ar at au be bo br ca ch cl co cr cu de dk do ec es fi fr gb gt hn ie it li lu mc mx ni nl no nz pa pe pr pt py se sv uk us uy va ve za", charsets: western},
	{first: 6, step: 0.25, letters: "íðóáöúþæéýø", regions: "fo is", charsets: western},
	{first: 5, step: 0.4, letters: "ıüçşğöâîû", regions: "az cy tr", charsets: []encoding.Encoding{charmap.Windows1254}},
	{first: 5, step: 0.4, letters: "łóęńżśąźć", regions: "pl", charsets: centralEuropean},
	{first: 5, step: 0.25, letters: "áíčéťýžšúřľěóůňôäďĺŕ", regions: "cz sk", charsets: centralEuropean},
	{first: 5, step: 0.4, letters: "áéíóöőüúű", regions: "hu", charsets: centralEuropean},
	{first: 4.5, step: 0.5, letters: "ăţşîâ", regions: "md ro", charsets: centralEuropean},
	{first: 5, step: 0.4, letters: "čšžćđ", regions: "ba hr me rs si", charsets: centralEuropean},
	{first: 5, step: 0.25, letters: "šųėįąžčūę", regions: "lt", charsets: baltic},
	{first: 4.5, step: 0.4, letters: "āēīšņļūžķģč", regions: "lv", charsets: baltic},
	{first: 5, step: 0.5, letters: "äõüšöž", regions: "ee", charsets: baltic},
	{first: 3.4, step: 0.16, letters: "αορτνικςλσμευπίάηγόέδβφωήχύθζώξψϊϋΐΰ", regions: "cy gr", charsets: []encoding.Encoding{charmap.Windows1253, charmap.ISO8859_7}},
	{first: 3, step: 0.17, letters: "аионеркслвтдмуйпгябьчзфыхшцжэющъё", regions: "by kg kz md ru su ua uz", charsets: cyrillic},
	{first: 3, step: 0.17, letters: "аонреісквилтьмдупйгбязчцхжшфїєющґ", regions: "ua", charsets: cyrillic},
	{first: 3, step: 0.17, letters: "аінрсклевытядомбугўчпзэцйьшёхжфю", regions: "by", charsets: cyrillic},
	{first: 3, step: 0.17, letters: "аиноерсктлвдмупгбяъфйзцчхшжющь", regions: "bg", charsets: cyrillic},
	{first: 3, step: 0.17, letters: "аиеорнтксупдвлмјзбгњчцшфжхљћђџ", regions: "ba me rs", charsets: cyrillic},
	{first: 3, step: 0.17, letters: "аиоенркствлдмјпгубзцчфшхжџњќљѓѕ", regions: "mk", charsets: cyrillic},
	{first: 3, step: 0.15, letters: "יוראלהנבמסדתקפשטגןחםעזכצףץך", regions: "il", charsets: []encoding.Encoding{charmap.Windows1255}},
	{first: 3, step: 0.17, letters: "ايلورنمتبدسةكفجعأحقهشزغخطإصضثئذآىءظؤ", regions: "ae bh dz eg iq jo kw lb ly ma om ps qa sa sd sy tn ye", charsets: arabic},
	{first: 3, step: 0.17, letters: "اورنلمستهيکدبشگزفپجآحعخقچطژئصغظضثذ", regions: "af ir", charsets: arabic},
	{first: 3.9, step: 0.11, letters: "ารอนเก่มัลงดี้สตวยบิแ์คปทหขะูจไพชโุืซใำฟถภณ็ผษศธญฐึฮๆ", regions: "th", charsets: []encoding.Encoding{charmap.Windows874}},
	{first: 7, letters: "あいうえおかきくけこさしすせそたちつてとなにぬねのはひふへほまみむめもやゆよらりるれろわをんがぎぐげござじずぜぞだでどばびぶべぼぱぴぷぺぽっゃゅょぁぃぅぇぉアイウエオカキクケコサシスセソタチツテトナニヌネノハヒフヘホマミムメモヤユヨラリルレロワヲンガギグゲゴザジズゼゾダデドバビブベボパピプペポッャュョァィゥェォヴー定用語示力使設数字出動再入文有合行生画名最開変時更大中保加成前度国全現取場新情明続読無分間量理終正想実作小見上高下色後次方回本部目音私君愛恋夢空花心夜雪月風雨星海日人一二三東京年歌曲声光世界少女", regions: "jp", charsets: []encoding.Encoding{japanese.ShiftJIS, japanese.EUCJP}, everyday: [2]byte{0x88, 0xcf}},
	{first: 8.5, letters: "的件用文语输在器频数字有选置出使为不新一设加示定时可斯要尔中标个视无显目更将列码到名制以本亚动法式下存和入编放表度是接行拉项自应系开择启安认大您包关位或已于取音模幕配克部特间所指里过上程流录播装内人国地面手前提方效多会路理节这发没利被马保通类任索当主从支德我你他她爱情心歌曲天夜月风雨花雪海星空梦李王张陈林周刘小生明红光美年来去了说想那最长城老水远", regions: "cn sg", charsets: []encoding.Encoding{simplifiedchinese.GBK}, everyday: [2]byte{0xb0, 0xd7}},
	{first: 8.5, letters: "的用檔定訊設式選使器語在入字不目有視要個新示動無時取一可裝名中程顯音位安法以為除或列資碼件項標到下作體文單數更您開加系模已對重前出所面過行元放解指存請格置此連路將能號是會度如移本間者分上和正這統無端多大比關道建表國自立果與相始後工圖換清執支網該理類記流合節拉主同套線題方小完克全其共頁提外我你他她愛情心歌曲天夜月風雨花雪海星空夢李王張陳林周劉生明紅光美年來去了說想那最長城老水遠", regions: "hk mo tw", charsets: []encoding.Encoding{traditionalchinese.Big5}, everyday: [2]byte{0xa4, 0xc6}},
	{first: 7.5, letters: "스이리의아시사라영선기마레우주동구학오트회드인교나로르년고화제대도하전토지그수카키초코유원장타미음노산니야안비터공브에즈성세테무일국자클계랜알가루소등역어남다업크정현호중보커부파메경과페상거목행박천신모방민발러후포린김군덕삼관실만독막북진버급본조볼결픽단콜강건감왕서너내마한은는을날밤별꽃눈랑", regions: "kr", charsets: []encoding.Encoding{korean.EUCKR}, everyday: [2]byte{0xb0, 0xc8}},
}

// letterCosts maps the letters of each language to their costs.
var letterCosts = sync.OnceValue(func() map[*language]map[rune]float64 {
	result := make(map[*language]map[rune]float64, len(languages))
	for _, l := range languages {
		costs := make(map[rune]float64)
		for i, r := range []rune(l.letters) {
			costs[r] = l.first + l.step*float64(i)
		}
		result[l] = costs
	}
	return result
})

// cost rates text as decoded from charset. ASCII characters cost nothing:
// every charset reads them alike.
func (l *language) cost(text string, charset encoding.Encoding) float64 {
	costs := letterCosts()[l]
	total := 0.0
	var before, previous, letter rune // last two characters, last letter
	upperRun := 0
	for _, r := range text {
		if r >= utf8.RuneSelf {
			total += l.runeCost(costs, r, charset)
		}
		// Misread UTF-8 has "Ã" before a symbol. Portuguese words end in "Ã" too.
		if previous == 'Ã' && r >= utf8.RuneSelf && !isLetter(r) && !strings.ContainsRune("\u00a0’…", r) || before == 'Ã' && previous == '…' && isLetter(r) {
			total += costGlued
		}
		if isLetter(r) {
			adjoining := isLetter(previous)
			switch {
			case letter != 0 && isLatin(r) != isLatin(letter):
				total += costSwitch
				if adjoining {
					total += costMixed
				}
			case adjoining && r >= utf8.RuneSelf && previous >= utf8.RuneSelf && isLatin(r):
				total += costAdjacent
			}
			// "ß" also stands in capitalized words.
			if adjoining && r != 'ß' && previous != 'ß' && (unicode.IsUpper(r) && unicode.IsLower(previous) || unicode.IsLower(r) && upperRun > 1) {
				total += costCase
			}
			switch {
			case previous == 'º' || previous == 'ª': // ends words, as in "Nº 5"
				total += costGlued
			case (previous == '£' || previous == '×') && isLatin(r): // stand before numbers or alone
				total += costGlued
			case !adjoining && previous >= utf8.RuneSelf && isLetter(before) && !strings.ContainsRune("\u00a0–—‘’…·", previous):
				total += costGlued
			}
			letter = r
		}
		if unicode.IsUpper(r) {
			upperRun++
		} else {
			upperRun = 0
		}
		before, previous = previous, r
	}
	return total
}

func (l *language) runeCost(costs map[rune]float64, r rune, charset encoding.Encoding) float64 {
	if cost, ok := costs[unicode.ToLower(r)]; ok {
		return cost
	}
	switch {
	case r == utf8.RuneError || unicode.IsControl(r):
		return costInvalid
	case strings.ContainsRune("\u00a0–—‘’‚“”„…•«»´°·№™®©¡¿ºª£½×、。・「」『』（）！？：", r):
		return costPunct
	case l.everyday[1] == 0:
		return costForeign
	}
	if raw, err := charset.NewEncoder().String(string(r)); err == nil && len(raw) == 2 && raw[0] >= l.everyday[0] && raw[0] <= l.everyday[1] {
		return costEveryday
	}
	return costRare
}

func isLetter(r rune) bool { return unicode.In(r, unicode.Letter, unicode.Mark) }

func isLatin(r rune) bool { return unicode.Is(unicode.Latin, r) }

// titleDecoder converts the titles of one stream to UTF-8.
type titleDecoder struct {
	// regions hold the country and top-level domain of the station.
	regions []string
	// known is the last language besides the Western default that a title was
	// unambiguously in.
	known *language
}

func newTitleDecoder(station Station) titleDecoder {
	regions := []string{strings.ToLower(strings.TrimSpace(station.Country))}
	if parsed, err := url.Parse(station.URL); err == nil {
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		// Few .me and .ly sites are from Montenegro and Libya.
		if domain := host[strings.LastIndexByte(host, '.')+1:]; domain != "me" && domain != "ly" {
			regions = append(regions, domain)
		}
	}
	return titleDecoder{regions: regions}
}

func (d *titleDecoder) decode(raw []byte) string {
	text := string(raw)
	if utf8.Valid(raw) {
		if original, ok := misreadBytes(text); ok {
			return d.guess(original, text)
		}
		return text
	}
	if damagedUTF8(raw) {
		return strings.TrimSuffix(strings.ToValidUTF8(text, "\ufffd"), "\ufffd")
	}
	return d.guess(raw, "")
}

// guess returns the cheapest reading of raw. A non-empty received is a valid
// title that is kept unless raw reads clearly better in another charset.
func (d *titleDecoder) guess(raw []byte, received string) string {
	type reading struct {
		text     string
		cost     float64
		language *language
		charset  encoding.Encoding
	}
	var readings []reading
	regionKnown, westernRegion := slices.ContainsFunc(languages, d.regional), d.regional(languages[0])
	for i, l := range languages {
		charsets := l.charsets
		if utf8.Valid(raw) {
			charsets = append(slices.Clip(charsets), unicodeenc.UTF8)
		}
		for j, charset := range charsets {
			decoded, err := charset.NewDecoder().Bytes(raw)
			if err != nil {
				continue
			}
			text := string(decoded)
			rated := text
			// These words are as common as ASCII ones.
			switch {
			case i == 0:
				rated = westernWord.ReplaceAllString(text, "$1$2$3$4")
			case d.regional(l):
				rated = localAnd.ReplaceAllString(text, "$1$2")
			}
			cost := l.cost(rated, charset)
			if !d.regional(l) {
				switch {
				case i == 0 || l == d.known:
				case strings.ContainsFunc(l.letters, isLatin):
					cost += costOtherWest
				default:
					cost += costOther
				}
				// The known language is as good as a local one, except where
				// one foreign title would then spoil the Western ones.
				if regionKnown && (l != d.known || westernRegion) {
					cost += costElsewhere
				}
			}
			if j > 0 && charset != unicodeenc.UTF8 {
				cost += costOldCode
			}
			switch {
			case received == "" || text == received:
			case charset == unicodeenc.UTF8:
				cost += costRepairUTF
			default:
				cost += costRepair
			}
			readings = append(readings, reading{text, cost, l, charset})
		}
	}
	slices.SortStableFunc(readings, func(a, b reading) int { return cmp.Compare(a.cost, b.cost) })
	best := readings[0]
	// Other languages' charsets that read this title alike differ on the next.
	rival := slices.IndexFunc(readings, func(r reading) bool { return !slices.Contains(best.language.charsets, r.charset) })
	if best.language != languages[0] && readings[rival].cost-best.cost >= leadKnown {
		d.known = best.language
	}
	// A lone accented letter or symbol also reads as another language, and so do
	// the extra letters of a Western alphabet, as in "ÅÄÖ". Away from where it is
	// spoken, leaving the Western reading takes a clear lead.
	western := readings[slices.IndexFunc(readings, func(r reading) bool { return r.language == languages[0] && r.charset == charmap.Windows1252 })]
	high := highBytes(raw)
	unclear := high == 1 || high > 2 && westernRegion && westernAlphabet.MatchString(western.text)
	if received == "" && unclear && !d.regional(best.language) && best.language != d.known {
		// A symbol against a letter ("Mg³a") is not a Western reading.
		keep := !symbolAtLetter.MatchString(western.text)
		// With no region, only a common Western letter may stand against a letter.
		if match := highAtLetter.FindStringSubmatch(western.text); !regionKnown && match != nil {
			keep = strings.Contains(languages[0].letters, strings.ToLower(match[1]+match[2]))
		}
		if western.cost-best.cost < leadKnown && keep {
			best = western
		}
	}
	// A title cut to a byte limit can end in half a character.
	return strings.TrimSuffix(best.text, "\ufffd")
}

// westernWord matches an accented letter that is a word of its own among ASCII
// ones, as in "La vita è bella", but neither an initial nor a whole song name.
// Other languages have hardly any.
var westernWord = regexp.MustCompile(`(?i)(^[ -\-/-@’]*|[a-z][ -\-/-@’]+)[àèéòóôåöæø]([ -\-/-@’]+[a-z])|([a-z][ '’]+)[àèéòóôåöæø]([ -\-/-@’]*$)`)

// localAnd matches the "and" of Cyrillic and Arabic stations between names in
// ASCII ("Timati и Natan"), the same bytes as "è" and "æ".
var localAnd = regexp.MustCompile(`([!-~] )[иو]( [!-~])`)

// westernAlphabet matches titles whose only non-ASCII characters are the extra
// letters of one alphabet: Swedish, Danish or German.
var westernAlphabet = regexp.MustCompile(`(?i)^(?:[åäö\x00-\x7f]+|[æøå\x00-\x7f]+|[äöü\x00-\x7f]+)$`)

// symbolAtLetter matches a non-ASCII non-letter next to a letter. Unicode
// counts "ª" and "º" as letters, but here they are symbols.
var symbolAtLetter = regexp.MustCompile(`\p{L}(?:[ªº]|[^\p{L}\x00-\x7f])|(?:[ªº]|[^\p{L}\x00-\x7f])\p{L}`)

// highAtLetter captures a non-ASCII character next to a letter.
var highAtLetter = regexp.MustCompile(`\p{L}([^\x00-\x7f])|([^\x00-\x7f])\p{L}`)

func highBytes(raw []byte) int {
	count := 0
	for _, b := range raw {
		if b >= utf8.RuneSelf {
			count++
		}
	}
	return count
}

func (d *titleDecoder) regional(l *language) bool {
	return slices.ContainsFunc(strings.Fields(l.regions), func(region string) bool { return slices.Contains(d.regions, region) })
}

// misreadBytes undoes a station's conversion of legacy bytes to UTF-8 as if
// they were Western. It reports false when text cannot stem from that.
func misreadBytes(text string) ([]byte, bool) {
	raw, high := make([]byte, 0, len(text)), false
	for _, r := range text {
		b := byte(r)
		if r > 0xff {
			var ok bool
			if b, ok = charmap.Windows1252.EncodeRune(r); !ok {
				return nil, false
			}
		}
		raw, high = append(raw, b), high || b >= utf8.RuneSelf
	}
	return raw, high
}

// damagedUTF8 reports whether raw is UTF-8 with a few broken characters, such
// as a title cut to a byte limit. Legacy text hardly ever forms valid
// multi-byte characters.
func damagedUTF8(raw []byte) bool {
	valid, broken := 0, 0
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		switch {
		case r == utf8.RuneError && size == 1:
			if !utf8.FullRune(raw) {
				return valid > 2*broken
			}
			broken++
			for size < len(raw) && size < 3 && raw[size]&0xc0 == 0x80 {
				size++
			}
		case size > 1:
			valid++
		}
		raw = raw[size:]
	}
	return valid >= 2*broken && valid > 0
}
