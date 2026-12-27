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

// MinSize is the smallest torrent, in bytes, that Check accepts.
const MinSize = 50 << 20

// Reason is why Check rejected a torrent; the empty Reason accepts it.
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
	adultWords = words(rot13.String(`kkk|cbea|zvys|nany|sp2|wni|baylsnaf|uragnv|oenmmref|oynpxrq|ghful|ivkra|fklcea|onatoebf|ernyvglxvatf|cbeaevcf|kik`))
	videoDisc  = words(`dvd\d*|blu-?ray|bd(?:25|50|66|100)?|bdmv|video_ts|uhd|remux|720p|1080[pi]|2160p`)
	adultCode  = regexp.MustCompile(`\b[A-Z]{2,6}-\d{3,5}\b`)
	warez      = words(`repack|fitgirl|dodi|crack(?:ed)?|portable|keygen|elamigos|codex|skidrow|gog|v\d+\.\d+`)
	course     = words(`udemy|course|tutorial|masterclass|skillshare|lynda|pluralsight`)
)

// words matches any of the alternatives as a whole word, case-insensitively.
// Underscores and dots separate words, as they do in release names.
func words(alternatives string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:` + alternatives + `)(?:$|[^\p{L}\p{N}])`)
}

// Check returns why the torrent should be rejected, or Accept. A torrent
// without files is judged as a single file named name of the given size. An
// .iso counts as video when the torrent or file name names a DVD or Blu-ray
// copy, and as software otherwise. Only the name is judged by scripts; nil
// scripts are those of DefaultScripts. The verdict of Judge goes before every
// other reason.
func Check(name string, size int64, files []File, scripts Scripts) Reason {
	return Judge(name, files).Check(size, scripts)
}

// Check is the function Check of the torrent judged.
func (j Judged) Check(size int64, scripts Scripts) Reason {
	if j.reason != Accept {
		return j.reason
	}
	name, files := j.name, j.files
	if len(files) == 0 {
		files = []File{{Path: name, Size: size}}
	}
	if isAdult(name) || anyPath(files, isAdult) {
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
		c := categorize(f.Path)
		if c == discImage {
			c = software
			if videoDisc.MatchString(name) || videoDisc.MatchString(f.Path) {
				c = video
			}
		}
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

func isAdult(s string) bool {
	return adultWords.MatchString(s) || adultCode.MatchString(s)
}

func anyPath(files []File, match func(string) bool) bool {
	for _, f := range files {
		if match(f.Path) {
			return true
		}
	}
	return false
}

func categorize(p string) category {
	return extensions[strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))]
}
