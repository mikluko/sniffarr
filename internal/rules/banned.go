package rules

import (
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"sarak.sh/mikluko/sniffarr/internal/rot13"
)

// BannedKeywords are keywords.banned of bitmagnet's
// internal/classifier/classifier.core.yml at commit f70352f, MIT licensed as
// LICENSE.bitmagnet beside this file says. In a keyword "*" is any run of
// letters and digits, " " one other character and "#" one digit; "?", "|"
// and parentheses are a regular expression's.
var BannedKeywords = strings.Split(rot13.String(`cn?rqb(svy*|cuvy*)?
cergrra
cgup
cgfp
yfone
yfz
haqrentr
urorsvyvn
bcin
puvyq ?cbea*
puvyq ?ybire*
cbeab ?puvyq*
xvqq(l*|vr*) ?cbea
lbhat ?ivqrb ?zbqryf
puvyqshttn
xvaqrexhgwr
liz
(#|10|11|12|13|14|15|16|17) ?l ?b`), "\n")

// BannedVersion numbers what IsBanned matches: any change to that takes the
// next number, and a refusal by another version no longer stands.
const BannedVersion = 1

// MaxText is the most bytes a torrent's name and file paths may have together
// for Judge to read them, and MaxName the most of one of them.
const (
	MaxText = 4 << 20
	MaxName = 64 << 10
)

// maxRead is the most bytes the patterns read for one verdict, a name counted
// for each pattern in each form it is read in. It bounds the time, which
// MaxText does not: by its spelling, a name is read once or dozens of times.
const maxRead = 2 * MaxText

// shortMatch is the most characters of a match that random identifiers hold
// by chance.
const shortMatch = 4

// separator is a character other than a letter or a digit; suffix makes a word
// a plural or a possessive, and plural is it or nothing.
const (
	separator = `[^\p{L}\p{N}]`
	suffix    = `['\x{2019}]?[s\x{455}z]`
	plural    = `(?:` + suffix + `)?`
)

// lookalikes are the digits, symbols and Cyrillic letters read as a Latin
// letter.
var lookalikes = map[rune]string{
	'a': "4@\u0430", 'b': "68\u0432\u044c", 'c': "\u0441", 'd': "\u0501", 'e': "3\u0435\u0451",
	'g': "69\u050d", 'h': "\u043d\u04bb", 'i': "1!|\u0456\u0457", 'j': "\u0458", 'k': "\u043a",
	'l': "1!|\u04cf", 'm': "\u043c", 'o': "0\u043e", 'p': "\u0440", 'q': "\u051b", 'r': "\u0433",
	's': "5$\u0455", 't': "7\u0442", 'w': "\u051d", 'x': "\u0445", 'y': "\u0443\u04af", 'z': "2",
}

// roughly matches every name IsBanned does and few others; bannedLong and
// bannedShort tell the two apart.
var roughly, bannedLong, bannedShort = bannedPatterns(BannedKeywords)

// bannedPatterns are of the keywords, each in the plural or not. rough matches
// one that no letter stands before. long matches one longer than shortMatch, or
// several glued together, that no letter is glued to and that cuts no number in
// two: a single search, so its time grows in step with the name's length, which
// a search anew from each match would not. short captures one of the others, for
// standsAlone to judge; what it matches is too brief for such searches to add
// up.
func bannedPatterns(keywords []string) (rough, long, short *regexp.Regexp) {
	syntax := []string{"*", `[\p{L}\p{N}]*`, "#", `\d`}
	for r := 'a'; r <= 'z'; r++ {
		syntax = append(syntax, string(r), "["+string(r)+lookalikes[r]+"]")
	}
	characters := strings.NewReplacer(syntax...)
	var words, last, alone, brief []string
	for _, k := range withoutGroups(keywords) {
		p := spelled(k, characters)
		words, last = append(words, p+plural), append(last, closed(p))
		if isShort(k) {
			brief = append(brief, p+plural)
		} else {
			alone = append(alone, closed(p))
		}
	}
	word := either(words...)
	return regexp.MustCompile(`(?i)(?:^|[^\p{L}])` + word),
		regexp.MustCompile(`(?i)` + either(opened(alone), opened(words)+word+`*`+either(last...))),
		regexp.MustCompile(`(?i)(?:^|[^\p{L}])(` + either(brief...) + `)(?:$|[^\p{L}])`)
}

func either(patterns ...string) string { return "(?:" + strings.Join(patterns, "|") + ")" }

// withoutGroups returns the keywords with "a(b)?" as the two "a" and "a(b)".
func withoutGroups(keywords []string) []string {
	var out []string
	for _, k := range keywords {
		if word, group, ok := strings.Cut(strings.TrimSuffix(k, "?"), "("); ok && strings.HasSuffix(k, ")?") {
			out = append(out, word, word+"("+group)
			continue
		}
		out = append(out, k)
	}
	return out
}

var optional = regexp.MustCompile(`.\?`)

// isShort reports whether a keyword, as an age does, has a match of shortMatch
// characters or fewer.
func isShort(keyword string) bool {
	return strings.Contains(keyword, "#") || len(optional.ReplaceAllString(keyword, "")) <= shortMatch
}

// opened is any of the patterns after what may stand before it: no letter, and
// no digit where it begins with one. A pattern that begins with no class of
// letters is an age, which begins with a digit.
func opened(patterns []string) string {
	var letters, digits []string
	for _, p := range patterns {
		class, rest, _ := strings.Cut(p, "]")
		if !strings.HasPrefix(p, "[") {
			digits = append(digits, p)
			continue
		}
		letter, digit := divided(class + "]")
		letters = append(letters, letter+rest)
		if digit != "" {
			digits = append(digits, digit+rest)
		}
	}
	return either(`(?:^|[^\p{L}])`+either(letters...), `(?:^|`+separator+`)`+either(digits...))
}

// closed is a pattern, in the plural or not, before what may stand after it:
// no letter, and no digit where it ends with one. A pattern that ends with no
// class of letters ends with any run of letters and digits.
func closed(pattern string) string {
	const beforeLetter = `(?:$|[^\p{L}])`
	if !strings.HasSuffix(pattern, "]") {
		return pattern + plural + beforeLetter
	}
	at := strings.LastIndex(pattern, "[")
	letter, digit := divided(pattern[at:])
	ends := []string{pattern[at:] + suffix + beforeLetter, letter + beforeLetter}
	if digit != "" {
		ends = append(ends, digit+`(?:$|`+separator+`)`)
	}
	return pattern[:at] + either(ends...)
}

// divided returns a class of characters without its digits, and the class of
// its digits, "" for none.
func divided(class string) (letter, digit string) {
	var letters, digits strings.Builder
	for _, r := range strings.Trim(class, "[]") {
		if unicode.IsNumber(r) {
			digits.WriteRune(r)
		} else {
			letters.WriteRune(r)
		}
	}
	if digits.Len() == 0 {
		return class, ""
	}
	return "[" + letters.String() + "]", "[" + digits.String() + "]"
}

// spelled is the pattern of a keyword, its characters replaced. It takes more
// than the list's " ?" does: any run of separators between two words, the
// first in the plural or not, and a dash inside a plain word longer than
// shortMatch. After the number of an age it takes one at most.
func spelled(keyword string, characters *strings.Replacer) string {
	parts, between := strings.Split(keyword, " ?"), plural+separator+"*"
	if len(keyword) > shortMatch && !strings.ContainsAny(keyword, "?*#(") {
		parts, between = strings.Split(keyword, ""), `\p{Pd}?`
	}
	for i, p := range parts {
		parts[i] = characters.Replace(p)
	}
	if strings.Contains(keyword, "#") {
		return parts[0] + separator + "?" + strings.Join(parts[1:], separator+"*")
	}
	return strings.Join(parts, between)
}

// reader reads names with the patterns, any number at once. Once left, the
// bytes they may still read, is negative it matches nothing more.
type reader struct{ left atomic.Int64 }

// read counts n bytes as read, and reports whether they may be.
func (r *reader) read(n int) bool { return r.left.Add(-int64(n)) >= 0 }

// spells reports whether s has a match of bannedLong, or one of bannedShort
// with at least so many letters that stands by itself.
func (r *reader) spells(s string, letters int) bool {
	if !r.read(len(s)) || !roughly.MatchString(s) || !r.read(2*len(s)) {
		return false
	}
	if bannedLong.MatchString(s) {
		return true
	}
	for from := 0; ; {
		m := bannedShort.FindStringSubmatchIndex(s[from:])
		if m == nil {
			return false
		}
		start, end := from+m[2], from+m[3]
		if countLetters(s[start:end]) >= letters && standsAlone(s[:start], s[start:end], s[end:]) {
			return true
		}
		_, size := utf8.DecodeRuneInString(s[start:])
		from = start + size
	}
}

// standsAlone reports whether match, between before and after, is a word
// there. A digit ends a word, yet two digits side by side are one number,
// and a letter glued to the digits around a match no longer than shortMatch
// makes it a part of an identifier.
func standsAlone(before, match, after string) bool {
	first, _ := utf8.DecodeRuneInString(match)
	last, _ := utf8.DecodeLastRuneInString(match)
	left, _ := utf8.DecodeLastRuneInString(before)
	right, _ := utf8.DecodeRuneInString(after)
	if inNumber(left, first) || inNumber(last, right) {
		return false
	}
	if utf8.RuneCountInString(match) <= shortMatch {
		left, _ = utf8.DecodeLastRuneInString(strings.TrimRightFunc(before, unicode.IsNumber))
		right, _ = utf8.DecodeRuneInString(strings.TrimLeftFunc(after, unicode.IsNumber))
	}
	return !unicode.IsLetter(left) && !unicode.IsLetter(right)
}

// IsBanned reports whether s, a torrent's name, a path of one of its files or
// a listing's title, advertises child sexual abuse material: whether Judge
// finds it Banned. No setting turns this off.
func IsBanned(s string) bool { return Judge(s, nil).Reason() == Banned }

// isBanned reports whether readsBanned is true of s, or of s with its percent
// escapes decoded.
func (r *reader) isBanned(s string) bool {
	text := s
	if strings.Contains(s, "%") && r.read(len(s)) {
		text = unescaped(s)
	}
	return r.readsBanned(s) || text != s && r.readsBanned(text)
}

// readsBanned reports whether s has one of BannedKeywords as whole words, as
// bannedPatterns reads them: as written, in compatibility form without
// invisible characters, or with letters set apart, and a match longer than
// shortMatch also among the words of CamelCase.
func (r *reader) readsBanned(s string) bool {
	if r.spells(s, 0) {
		return true
	}
	plain := unadorned(s)
	if plain != s && r.spells(plain, 0) {
		return true
	}
	if words, camel := splitCamel(plain); camel && r.spells(words, shortMatch+1) {
		return true
	}
	joined := joinSingles(plain)
	return joined != plain && r.spells(joined, 0)
}

// inNumber reports whether a and b, side by side, are of one number.
func inNumber(a, b rune) bool {
	return unicode.IsNumber(a) && unicode.IsNumber(b)
}

// unadorned returns s in compatibility form, without combining marks and
// invisible characters.
func unadorned(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return -1
		}
		return r
	}, norm.NFKD.String(s))
}

var escape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// unescaped returns s with its percent escapes decoded.
func unescaped(s string) string {
	return escape.ReplaceAllStringFunc(s, func(e string) string {
		c, _ := url.PathUnescape(e)
		return c
	})
}

// splitCamel sets the words and numbers of CamelCase apart, four in
// "HDCamelCase4". camel is false where nothing but numbers was set apart.
func splitCamel(s string) (split string, camel bool) {
	var out strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if i > 0 && startsWord(rs[i-1], r, rs[i+1:]) {
			out.WriteByte(' ')
			camel = camel || unicode.IsLetter(rs[i-1]) && unicode.IsLetter(r)
		}
		out.WriteRune(r)
	}
	return out.String(), camel
}

// startsWord reports whether r begins a word or a number of CamelCase after
// last and before rest.
func startsWord(last, r rune, rest []rune) bool {
	if unicode.IsUpper(r) && unicode.IsUpper(last) {
		return len(rest) > 0 && unicode.IsLower(rest[0])
	}
	return unicode.IsUpper(r) && unicode.IsLower(last) || unicode.IsLetter(r) && unicode.IsNumber(last) || unicode.IsNumber(r) && unicode.IsLetter(last)
}

func countLetters(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}

// joinSingles removes what separates letters and digits that stand alone.
func joinSingles(s string) string {
	var out strings.Builder
	var sep, word []rune
	var alone bool
	write := func() {
		if len(word) == 0 {
			return
		}
		if !alone || len(word) > 1 {
			out.WriteString(string(sep))
		}
		out.WriteString(string(word))
		alone = len(word) == 1
		sep, word = sep[:0], word[:0]
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			word = append(word, r)
			continue
		}
		write()
		sep = append(sep, r)
	}
	write()
	out.WriteString(string(sep))
	return out.String()
}

// Judged is a torrent's name and files with Judge's verdict on them; the zero
// Judged accepts a torrent without either.
type Judged struct {
	name   string
	files  []File
	reason Reason
}

// Judge reads the name and the paths of the files, which must not change
// while the result is in use. The verdict is TooLong when one of them has more
// than MaxName bytes or all have more than MaxText, of which it reads none, or
// when they take more than maxRead to read, and else Banned when one of them
// advertises child sexual abuse material.
func Judge(name string, files []File) Judged {
	j := Judged{name: name, files: files}
	text, longest := len(name), len(name)
	for _, f := range files {
		if f.Path != name {
			text, longest = text+len(f.Path), max(longest, len(f.Path))
		}
	}
	if longest > MaxName || text > MaxText {
		j.reason = TooLong
		return j
	}
	var r reader
	r.left.Store(maxRead)
	banned := r.isBanned(name)
	if r.anyBanned(files, name, min(1+text/MaxName, len(files), runtime.GOMAXPROCS(0))) || banned {
		j.reason = Banned
	}
	if r.left.Load() < 0 {
		j.reason = TooLong
	}
	return j
}

// anyBanned reports whether isBanned is true of the path of a file, other than
// name, reading so many at once. It does not stop at the first, so that what is
// left does not depend on which that is.
func (r *reader) anyBanned(files []File, name string, atOnce int) bool {
	var next atomic.Int64
	var banned atomic.Bool
	var wg sync.WaitGroup
	for range atOnce {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(files)) && r.left.Load() >= 0; i = next.Add(1) - 1 {
				if p := files[i].Path; p != name && r.isBanned(p) {
					banned.Store(true)
				}
			}
		})
	}
	wg.Wait()
	return banned.Load()
}

// Reason is the verdict: Accept, Banned or TooLong.
func (j Judged) Reason() Reason { return j.reason }

// On returns j when it is the verdict on the name and files, and judges them
// otherwise.
func (j Judged) On(name string, files []File) Judged {
	if j.name == name && slices.Equal(j.files, files) {
		return j
	}
	return Judge(name, files)
}
