// Package rulestest gives tests what the rules match by reference to their
// word lists, so that no test spells a term.
package rulestest

import (
	"regexp"
	"slices"
	"strings"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// BannedName returns a made-up name that rules.IsBanned matches.
func BannedName() string {
	i := slices.IndexFunc(rules.BannedKeywords, regexp.MustCompile(`^[a-z]+$`).MatchString)
	return "Holiday " + rules.BannedKeywords[i] + " 2020 1080p"
}

// Longest returns the name and files of the largest torrent rules.Judge accepts
// of a text it reads the most of: U+FDFA, 3 bytes, is read as those and as the
// 33 of its compatibility form. A path one letter longer makes it
// rules.TooLong.
func Longest() (name string, files []rules.File) {
	const read, reads, path = 2 * rules.MaxText, 3 + 33, 1000
	name = "Holiday"
	left := read - len(name)
	for ; left > path*reads; left -= path * reads {
		files = append(files, rules.File{Path: strings.Repeat("\uFDFA", path), Size: 1 << 30})
	}
	return name, append(files, rules.File{Path: strings.Repeat("a", left-len(".mkv")) + ".mkv", Size: 1 << 30})
}
