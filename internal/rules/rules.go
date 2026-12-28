// Package rules is the first-level filter for submitted torrents: it rejects
// by name and file extensions what is never taken in or worth classifying.
package rules

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"

	"sarak.sh/mikluko/sniffarr/internal/rot13"
)

// MinSize is the smallest torrent, in bytes, that Judged.Check accepts.
const MinSize = 50 << 20

// Reason is why Judged.Check rejected a torrent; the empty Reason accepts it.
type Reason string

const (
	Accept Reason = ""
	// Banned is a torrent whose name or a file path advertises child sexual
	// abuse material; its rejection neither keeps nor logs the name.
	Banned Reason = "banned"
	// TooLong is a torrent whose names are too long to be judged; its
	// rejection neither keeps nor logs the name.
	TooLong  Reason = "toolong"
	Adult    Reason = "adult"
	Software Reason = "software"
	Book     Reason = "book"
	Course   Reason = "course"
	Small    Reason = "small"
	NoMedia  Reason = "nomedia"
	Script   Reason = "script"
)

// DefaultScripts is the list ParseScripts reads from an empty one.
const DefaultScripts = "Latin,Cyrillic"

// Scripts are the writing systems whose letters a torrent's name may have.
type Scripts []*unicode.RangeTable

var defaultScripts, _ = ParseScripts(DefaultScripts)

// ParseScripts returns the scripts of a comma-separated list of
// unicode.Scripts names, or of DefaultScripts when the list is empty.
func ParseScripts(list string) (Scripts, error) {
	if strings.TrimSpace(list) == "" {
		list = DefaultScripts
	}
	var out Scripts
	for name := range strings.SplitSeq(list, ",") {
		t, ok := unicode.Scripts[strings.TrimSpace(name)]
		if !ok {
			return nil, fmt.Errorf("unknown script %q", strings.TrimSpace(name))
		}
		out = append(out, t)
	}
	return out, nil
}

// allows reports whether every letter of s is of the scripts, or of the
// Common or Inherited script.
func (sc Scripts) allows(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.In(r, unicode.Common, unicode.Inherited) && !unicode.In(r, sc...) {
			return false
		}
	}
	return true
}

// File is one file of a torrent.
type File struct {
	Path string
	Size int64
}

type category int

const (
	other category = iota
	video
	audio
	book
	software
	discImage
)

var extensions = map[string]category{"iso": discImage}

func init() {
	for c, exts := range map[category]string{
		video:    "mkv mp4 avi m2ts ts wmv mov m4v vob webm flv",
		audio:    "flac mp3 m4a ogg opus wav ape dsf wv aac alac",
		book:     "pdf epub fb2 djvu cbr cbz mobi azw3 doc docx txt",
		software: "exe apk dmg msi pkg appimage deb rpm bin cab dll xapk nsp xci",
	} {
		for e := range strings.FieldsSeq(exts) {
			extensions[e] = c
		}
	}
}

var (
	adultWords = words(rot13.String(`sp2|wni|fklcea|onatoebf|ernyvglxvatf|cbeaevcf|kik|nany[ ._-]+frk|(?:cbea|kkk)[ ._-]+cnebql`))
	// adultSites names sites, studios and genres, adultRussian says the same
	// in Russian words and phrases. A word ordinary titles have stays out of
	// all three: a title refused at intake is never queued again. It goes into
	// adultShared, or is taken only as releases write it.
	adultSites = words(rot13.String(`anhtugl[ ._-]?nzrevpn(?:ie)?|qvtvgnycynltebhaq|rivynatry|whyrfwbeqna|arjfrafngvbaf|ryrtnagnatry|` +
		`qrivyfsvyz|qbepry[ ._-]?pyho|wnpdhvrrgzvpury(?:[ ._-]?gi)?|wnpdhvr[ ._-]?rg[ ._-]?zvpury[ ._-]?gi|frkneg|zrgnegk?|urter-?neg|oynpxrqenj|ghfulenj|` +
		`snxruho|snxrgnkv|snxrntrag|choyvpntrag|onatohf|cnffvbauq|nqhyggvzr|21frkghel|21anghenyf|fjrrgfvaare|` +
		`gjvfglf|oenmmrefrkkgen|zlys|nanyivqf|frkzrk|pmrpupnfgvat|pmrpufgerrgf|pmrpuie|ieonatref|iecbea|` +
		`jnaxmie|onqbvaxie|frkyvxrerny|jbbqznapnfgvatk|cbeauhocerzvhz|(?:cbeauho|kivqrbf|kunzfgre|kakk|lbhcbea|erqghor|baylsnaf|oenmmref|oynpxrq|ghful|ivkra)\.pbz|` +
		`fcnaxonat|znalivqf|pyvcf4fnyr|pungheongr|fgevcpung|zlserrpnzf|pnzfbqn|obatnpnzf|yvirwnfzva|snafyl|` +
		`pnevoornapbz|1cbaqb|urlmb|cnpbcnpbznzn|gbxlb-?ubg|oybjwbof?|tnatonat|pernzcvr|phzfubgf?|` +
		`ohxxnxr|sbbgwbo|shgnanev|ehffxbr[ ._-]+cbeab|qbznfuarr[ ._-]+cbeab`))
	adultRussian = words(rot13.Cyrillic(`яюаэге(?:р|г|ш|ющ)|яюаэюаюышъ(?:ш|ют)?|яюаэюърбвшэу(?:ш|ют)?|яюаэюбсюаэшъ(?:ш)?|яюаэюяюфсюаъ(?:р|ш)|` +
		`(?:агббъюх|фюьриэхх|зрбвэюх)[ ._-]+яюаэю|яюаэю[ ._-]+(?:тшфхю|аюышъш?)|рэры|` +
		`рэрымэ(?:лщ|юую)[ ._-]+бхъбр?|ьшэхвзшж(?:р|л)|ьшэхвл|ьшэмхв|уыгсюъшщ[ ._-]+ьшэхв|` +
		`ъгээ?шышэугб|рэшышэугб|уагяяютге(?:р|г|ш)|ьць|цьц|фаюзъ(?:р|ш)|хсы(?:п|о|ш)|тлхсры(?:р|ш)?|тлхсрвм|` +
		`сгъъръх|бваряюэ(?:юь|л|р|х)?|дшбвшэу|ърьиюв(?:л|ют)?`))
	// adultReleased is a word of adultShared as only adult releases write it: a
	// site immediately before a date, a site as an opening tag in square
	// brackets, the genre's tag after a date, more words after it or not.
	// That tag alone is a film's title and a Roman number.
	adultReleased = words(`(?:` + rot13.String(`baylsnaf|oenmmref|oynpxrq|ghful|ivkra`) + `)[ ._-]+[(\[]?` + date + `[])]?|` +
		`^\[(?:` + rot13.String(`baylsnaf|oenmmref|oynpxrq|ghful|ivkra|uragnv`) + `)\]|` +
		`[(\[]?` + date + `[])]?[ ._-](?:.*[ ._-])?` + rot13.String(`kkk`))
	// adultShared are the words adult names share with ordinary titles, those of
	// one subject in one string. Two subjects make a name adult, one does not:
	// a documentary on the trade names both a site and its product.
	adultShared = subjects(
		`cbea яюаэю baylsnaf oenmmref oynpxrq ghful ivkra`,
		`kkk`,
		`zvys`,
		`nany рэрымэлщ рэрымэрп рэрымэюх рэрымэлх рэрымэюую рэрымэющ рэрымэле рэрымэль рэрымэго`,
		`uragnv ехэврщ`,
		`qrrcguebng`,
		`fvgrevc`,
	)
	// date is a calendar date as releases write one: the year first, in four
	// digits or two, or last in four, dots, dashes or spaces between, brackets
	// around. A year alone, as in a film's name, is no date.
	date      = `\d\d(?:\d\d)?[ ._-]\d\d[ ._-]\d\d(?:\d\d)?`
	videoDisc = words(`dvd\d*|blu-?ray|bd(?:25|50|66|100)?|bdmv|video_ts|uhd|remux|720p|1080[pi]|2160p`)
	// adultCode is a code as adult releases write it: a few capital letters, a
	// dash and digits.
	adultCode = regexp.MustCompile(`\b[A-Z]{2,6}-\d{3,5}\b`)
	// year matches a code whose digits are a year: exactly four after the dash,
	// 19xx or 20xx.
	year = regexp.MustCompile(`-(?:19|20)\d{2}$`)
	// titleCode is a code that is an ordinary work's title: the SCP series,
	// any of its numbers, and THX-1138.
	titleCode = regexp.MustCompile(`(?i)\b(?:SCP-\d{3,4}|THX-1138)\b`)
	warez     = words(`repack|fitgirl|dodi|crack(?:ed)?|portable|keygen|elamigos|codex|skidrow|gog|v\d+\.\d+`)
	course    = words(`udemy|course|tutorial|masterclass|skillshare|lynda|pluralsight`)
)

// words matches any of the alternatives as a whole word, case-insensitively.
// Underscores and dots separate words, as they do in release names.
func words(alternatives string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` + alternatives + `)(?:$|[^\p{L}\p{N}])`)
}

// subjects returns the number of the string each word stands in, from 1, the
// words decoded by rot13.String and rot13.Cyrillic.
func subjects(encoded ...string) map[string]int {
	out := map[string]int{}
	for i, words := range encoded {
		for w := range strings.FieldsSeq(rot13.String(rot13.Cyrillic(words))) {
			out[w] = i + 1
		}
	}
	return out
}

// Check returns why the torrent judged, of the given size, should be rejected,
// or Accept. A torrent without files is judged as a single file of that name
// and size. An .iso counts as video when the torrent or file name names a DVD
// or Blu-ray copy, and as software otherwise. Only the name is judged by
// scripts; nil scripts are those of DefaultScripts. The verdict of Judge goes
// before every other reason.
func (j Judged) Check(size int64, scripts Scripts) Reason {
	if j.reason != Accept {
		return j.reason
	}
	name, files := j.name, j.files
	if len(files) == 0 {
		files = []File{{Path: name, Size: size}}
	}
	if IsAdult(name, files) {
		return Adult
	}
	if warez.MatchString(name) {
		return Software
	}
	if course.MatchString(name) {
		return Course
	}
	if scripts == nil {
		scripts = defaultScripts
	}
	if !scripts.allows(name) {
		return Script
	}
	var bytes [software + 1]int64
	hasMedia := false
	for _, f := range files {
		c := categorizeIn(name, f.Path)
		bytes[c] += f.Size
		hasMedia = hasMedia || c == video || c == audio
	}
	media := bytes[video] + bytes[audio]
	switch {
	case bytes[software] > media:
		return Software
	case bytes[book] > media:
		return Book
	case !hasMedia:
		return NoMedia
	case size < MinSize:
		return Small
	}
	return Accept
}

// IsAdult reports whether a torrent advertises adult material: in its name, or
// in the paths of more than half of its video files.
func IsAdult(name string, files []File) bool {
	if isAdult(name) {
		return true
	}
	videos, adult := 0, 0
	for _, f := range files {
		if categorizeIn(name, f.Path) != video {
			continue
		}
		videos++
		if isAdult(f.Path) {
			adult++
		}
	}
	return 2*adult > videos
}

func isAdult(s string) bool {
	return adultWords.MatchString(s) || adultSites.MatchString(s) || adultRussian.MatchString(s) ||
		hasAdultCode(s) || isAdultShared(s)
}

// hasAdultCode reports whether s has a code as adult releases write it; a
// code whose digits are a year, whatever letters stand before them, and a
// code that is an ordinary work's title, are no code.
func hasAdultCode(s string) bool {
	for _, code := range adultCode.FindAllString(s, -1) {
		if year.MatchString(code) || titleCode.MatchString(code) {
			continue
		}
		return true
	}
	return false
}

// isAdultShared reports whether s has words of two subjects of adultShared, or
// one as adultReleased has it.
func isAdultShared(s string) bool {
	first := 0
	for w := range strings.FieldsFuncSeq(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		subject := adultShared[strings.ToLower(w)]
		if first != 0 && subject != 0 && subject != first {
			return true
		}
		first = max(first, subject)
	}
	return first != 0 && adultReleased.MatchString(s)
}

// categorizeIn is the category of the file at p in a torrent of that name, a
// disc image being a video where either names a DVD or Blu-ray copy.
func categorizeIn(name, p string) category {
	c := categorize(p)
	if c != discImage {
		return c
	}
	if videoDisc.MatchString(name) || videoDisc.MatchString(p) {
		return video
	}
	return software
}

func categorize(p string) category {
	return extensions[strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))]
}
