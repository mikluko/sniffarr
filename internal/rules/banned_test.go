package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net/url"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/require"
)

// published is the syntax of a keyword as its list defines it.
var published = strings.NewReplacer("*", `[\p{L}\p{N}]*`, " ", `[^\p{L}\p{N}]`, "#", `\d`)

// instances returns the strings re matches, taking "x" or a space for an
// open class, and both none and one of a repetition.
func instances(t *testing.T, re *syntax.Regexp) []string {
	t.Helper()
	switch re.Op {
	case syntax.OpEmptyMatch:
		return []string{""}
	case syntax.OpLiteral:
		return []string{strings.ToLower(string(re.Rune))}
	case syntax.OpCharClass:
		var small []string
		size := 0
		for i := 0; i < len(re.Rune); i += 2 {
			size += int(re.Rune[i+1]-re.Rune[i]) + 1
		}
		for i := 0; size <= 16 && i < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				small = append(small, string(r))
			}
		}
		if small != nil {
			return small
		}
		for _, c := range []rune{'x', ' '} {
			for i := 0; i < len(re.Rune); i += 2 {
				if re.Rune[i] <= c && c <= re.Rune[i+1] {
					return []string{string(c)}
				}
			}
		}
	case syntax.OpCapture:
		return instances(t, re.Sub[0])
	case syntax.OpQuest, syntax.OpStar:
		return append([]string{""}, instances(t, re.Sub[0])...)
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			out = append(out, instances(t, sub)...)
		}
		return out
	case syntax.OpConcat:
		out := []string{""}
		for _, sub := range re.Sub {
			var next []string
			for _, tail := range instances(t, sub) {
				for _, head := range out {
					next = append(next, head+tail)
				}
			}
			out = next
		}
		return out
	}
	require.Failf(t, "no instance", "op %v", re.Op)
	return nil
}

// term is a string a keyword matches as published. A failure names the keyword
// by its index, never by what it matches.
type term struct {
	keyword int
	text    string
}

func terms(t *testing.T) []term {
	t.Helper()
	require.NotEmpty(t, BannedKeywords)
	var out []term
	for i, k := range BannedKeywords {
		re, err := syntax.Parse(published.Replace(k), syntax.Perl)
		require.NoError(t, err, "keyword %d", i)
		for _, s := range instances(t, re) {
			out = append(out, term{i, s})
		}
	}
	return out
}

func (m term) isAge() bool   { return m.text[0] >= '0' && m.text[0] <= '9' }
func (m term) isShort() bool { return len(m.text) <= shortMatch }

// gaps is how many of the characters are a space.
func (m term) gaps() int { return strings.Count(m.text, " ") }

func TestBannedKeywords(t *testing.T) {
	for _, m := range terms(t) {
		s := m.text
		for _, name := range []string{s, "Holiday " + s + " 2020", "holiday_" + s + "_2020.mkv", "Holiday." + strings.ToUpper(s) + ".2020", "[" + s + "]"} {
			require.True(t, IsBanned(name), "keyword %d", m.keyword)
		}
		require.False(t, IsBanned("Holiday qz"+s+" 2020"), "keyword %d inside a word", m.keyword)
		files := []File{{"Holiday/clip " + s + ".mkv", gib}}
		require.Equal(t, Banned, Judge("Holiday 2020", files).Check(gib, nil), "keyword %d in a path", m.keyword)
		require.Equal(t, Banned, Judge("Holiday "+s, nil).Check(gib, nil), "keyword %d without files", m.keyword)
	}
}

// Every digit, symbol and Cyrillic letter that passes for a Latin one, a
// choice each.
var (
	leet     = strings.NewReplacer("a", "4", "b", "8", "e", "3", "g", "9", "i", "1", "l", "1", "o", "0", "s", "5", "t", "7", "z", "2")
	symbols  = strings.NewReplacer("a", "@", "i", "!", "l", "|", "s", "$")
	cyrillic = strings.NewReplacer("a", "\u0430", "b", "\u044c", "c", "\u0441", "d", "\u0501", "e", "\u0435", "g", "\u050d", "h", "\u04bb", "i", "\u0456", "j", "\u0458", "k", "\u043a", "l", "\u04cf", "m", "\u043c", "o", "\u043e", "p", "\u0440", "q", "\u051b", "r", "\u0433", "s", "\u0455", "t", "\u0442", "w", "\u051d", "x", "\u0445", "y", "\u0443")
)

func apart(s, sep string) string {
	return strings.Join(strings.Split(strings.ReplaceAll(s, " ", ""), ""), sep)
}

// camel writes the words of s in CamelCase.
func camel(s string) string {
	var out strings.Builder
	for w := range strings.FieldsSeq(s) {
		out.WriteString(strings.ToUpper(w[:1]))
		out.WriteString(w[1:])
	}
	return out.String()
}

func fullWidth(s string) string {
	return strings.Map(func(r rune) rune {
		if r > ' ' && r < 0x7f {
			return r - '!' + 0xff01
		}
		return r
	}, s)
}

func TestBannedRespelled(t *testing.T) {
	all := terms(t)
	age := all[slices.IndexFunc(all, func(m term) bool { return m.isAge() && m.gaps() == 0 })].text
	oneWord := func(m term) bool { return !m.isAge() && m.gaps() == 0 }
	long := func(m term) bool { return !m.isAge() && !m.isShort() }
	shapes := map[string]struct {
		// of selects the terms the shape is for; nil selects all.
		of    func(term) bool
		spell func(string) string
	}{
		"digits after": {nil, func(s string) string { return s + "2020" }},
		// A digit glued before an age makes it another number.
		"digits before":     {func(m term) bool { return !m.isAge() }, func(s string) string { return "2020" + s }},
		"dotted":            {nil, func(s string) string { return apart(s, ".") }},
		"spaced":            {nil, func(s string) string { return apart(s, " ") }},
		"spaced widely":     {nil, func(s string) string { return apart(s, " - ") }},
		"dotted, a year":    {nil, func(s string) string { return apart(s, ".") + ".2020" }},
		"bracketed letters": {nil, func(s string) string { return "[" + apart(s, "][") + "]" }},
		"zero width":        {nil, func(s string) string { return apart(s, "\u200b") }},
		"soft hyphen":       {nil, func(s string) string { return apart(s, "\u00ad") }},
		"combining marks":   {nil, func(s string) string { return apart(s, "\u034f") }},
		"full width":        {nil, fullWidth},
		"plural":            {nil, func(s string) string { return s + "s" }},
		"plural in z":       {nil, func(s string) string { return s + "z" }},
		"possessive":        {nil, func(s string) string { return s + "'s" }},
		"possessive inside": {func(m term) bool { return !m.isAge() && m.gaps() > 0 }, func(s string) string { return strings.ReplaceAll(s, " ", "'s ") }},
		"plural inside":     {func(m term) bool { return !m.isAge() && m.gaps() > 0 }, func(s string) string { return strings.ReplaceAll(s, " ", "s ") }},
		"digits":            {nil, leet.Replace},
		"digits, spaced":    {nil, func(s string) string { return apart(leet.Replace(s), " ") }},
		"symbols":           {nil, symbols.Replace},
		"cyrillic":          {nil, cyrillic.Replace},
		"cyrillic, upper":   {nil, func(s string) string { return strings.ToUpper(cyrillic.Replace(s)) }},
		"percent escapes":   {nil, func(s string) string { return "2020%20%5B" + url.PathEscape(s) + "%5D%2C2020" }},
		"escaped, spaced":   {nil, func(s string) string { return "%5B" + url.PathEscape(apart(s, " ")) + "%5D" }},
		"escaped, wide":     {nil, func(s string) string { return url.PathEscape(fullWidth(s)) }},
		"escaped, a letter": {nil, func(s string) string { return apart(s, ".") + "%20x" }},
		"camel case":        {long, func(s string) string { return "Old" + camel(s) + "Photos" }},
		"camel case, year":  {long, func(s string) string { return "HD" + camel(s) + "2020x" }},
		"capitals":          {long, func(s string) string { return "old" + strings.ToUpper(strings.ReplaceAll(s, " ", "")) + "Photos" }},
		"twice":             {oneWord, func(s string) string { return s + s }},
		"an age after":      {oneWord, func(s string) string { return s + age }},
		"an age before":     {oneWord, func(s string) string { return age + s }},
		// The age is not read beside the year, and the term before it still is.
		"an age and a year": {long, func(s string) string { return s + leet.Replace(age) + "2020" }},
	}
	for shape, x := range shapes {
		for _, m := range all {
			if x.of == nil || x.of(m) {
				require.True(t, IsBanned("Holiday "+x.spell(m.text)+" 1080p"), "keyword %d, %s", m.keyword, shape)
			}
		}
	}
}

func TestBannedDashes(t *testing.T) {
	for _, m := range terms(t) {
		if m.isAge() || m.isShort() || strings.ContainsAny(BannedKeywords[m.keyword], "?*") {
			continue
		}
		for i := 1; i < len(m.text); i++ {
			for _, dash := range []string{"-", "\u2010", "\u2013"} {
				require.True(t, IsBanned("Holiday-"+m.text[:i]+dash+m.text[i:]+"-2020"), "keyword %d, a dash at %d", m.keyword, i)
			}
		}
	}
}

func TestBannedSeparators(t *testing.T) {
	for _, sep := range []string{" ", "  ", ".", ". ", "_", "-", " - ", "\u2013", " \u2013 ", "\u2014", "+", " + ", "&", " & ", "/", " / ", "\\", "|", ",", ", ", ": ", "~", "*", "#", "@", "!", "=", "'",
		"\u2022", "\u00b7", "\u2665", "\u00a0", "\u3000", "\t", "][", "] [", ")(", ") (", "}{", " -- ", "-----", "     ", "%20"} {
		for _, m := range terms(t) {
			for _, name := range []string{"Holiday" + sep + m.text + sep + "2020", m.text + sep + "2020", "2020" + sep + m.text} {
				require.True(t, IsBanned(name), "keyword %d beside %q", m.keyword, sep)
			}
			if m.gaps() > 0 && !m.isAge() {
				require.True(t, IsBanned("Holiday "+strings.ReplaceAll(m.text, " ", sep)+" 2020"), "keyword %d around %q", m.keyword, sep)
			}
		}
	}
	for _, pair := range []string{"()", "[]", "{}", "<>", "\"\"", "''", "\u00ab\u00bb", "\u201c\u201d", "\u3010\u3011"} {
		left, right := string([]rune(pair)[0]), string([]rune(pair)[1])
		for _, m := range terms(t) {
			require.True(t, IsBanned("Holiday"+left+m.text+right+"2020"), "keyword %d in %q", m.keyword, pair)
		}
	}
}

func TestBannedPlaces(t *testing.T) {
	for _, m := range terms(t) {
		s := m.text
		for _, name := range []string{s, s + ".mkv", s + ".7z", s + ".2020.mkv", s + " (2020)", "(2020) " + s, s + "'20", s + "2020-12-31",
			s + "/01.jpg", "Holiday/" + s + "/01.jpg", "Holiday " + s + "/01.jpg", "Holiday/" + s + " 01.jpg", "Holiday/01 " + s + ".jpg", `Holiday\` + s + `\01.jpg`} {
			require.True(t, IsBanned(name), "keyword %d in a name of %d characters", m.keyword, len(name))
		}
	}
}

// Past one separator a number and what follows it are a track's number and
// title; the letters of an age take any run of them.
func TestBannedAges(t *testing.T) {
	for _, m := range terms(t) {
		gap := strings.LastIndex(m.text, " ")
		if !m.isAge() || gap < 0 {
			continue
		}
		inside := gap == len(m.text)-2
		for _, sep := range []string{" - ", ". ", "  ", ") ", "/ ", " \u2013 "} {
			require.Equal(t, inside, IsBanned(m.text[:gap]+sep+m.text[gap+1:]+" Holiday.mp3"), "keyword %d around %q", m.keyword, sep)
		}
	}
}

// A number is not cut in two to read one part of it as letters.
func TestBannedWholeNumbers(t *testing.T) {
	for _, m := range terms(t) {
		if digit := leet.Replace(m.text[:1]); digit[0] >= '0' && digit[0] <= '9' {
			require.False(t, IsBanned("Holiday 20"+digit+m.text[1:]+" 1080p"), "keyword %d", m.keyword)
		}
	}
}

// A letter beyond the digits glued to a short match makes it a part of an
// identifier; a longer match is none.
func TestBannedGluedDigits(t *testing.T) {
	for _, m := range terms(t) {
		require.Equal(t, !m.isShort(), IsBanned("Holiday "+m.text+"2020x"), "keyword %d", m.keyword)
		if !m.isAge() {
			require.Equal(t, !m.isShort(), IsBanned("Holiday x2020"+m.text), "keyword %d", m.keyword)
		}
	}
}

// The time grows in step with the length of a name, whatever it repeats: here
// terms glued together, one that takes any run of letters and digits, at its
// end or inside, and the digits that spoil a match.
func TestBannedTime(t *testing.T) {
	const shorter, longer = 1 << 10, 1 << 13
	all := terms(t)
	first := func(is func(term) bool) string { return leet.Replace(all[slices.IndexFunc(all, is)].text) }
	openInside := slices.IndexFunc(BannedKeywords, func(k string) bool { return strings.Contains(k, "*|") && !strings.HasSuffix(k, "?") })
	inside, _, _ := strings.Cut(strings.ReplaceAll(BannedKeywords[openInside], "(", ""), "*")
	pieces := []string{
		first(func(m term) bool { return m.isAge() && m.gaps() == 0 }),
		first(func(m term) bool { return m.isShort() && !m.isAge() && leet.Replace(m.text[:1]) != m.text[:1] }),
		first(func(m term) bool { return strings.HasSuffix(BannedKeywords[m.keyword], "*") }),
		inside, "9", "x", " ",
	}
	took := func(unit string, size int) time.Duration {
		name := "9" + strings.Repeat(unit, size/len(unit)) + "9x"
		start := time.Now()
		IsBanned(name)
		return time.Since(start)
	}
	for i := range len(pieces) * len(pieces) * len(pieces) {
		at := []int{i % len(pieces), i / len(pieces) % len(pieces), i / len(pieces) / len(pieces)}
		unit := pieces[at[0]] + pieces[at[1]] + pieces[at[2]]
		// The longer name takes 8 times as long, or 64 times under a rule that
		// searches anew from each match. A busy host may spoil a measurement,
		// not ten.
		inStep := false
		for range 10 {
			if inStep = took(unit, longer) < 3*longer/shorter*took(unit, shorter); inStep {
				break
			}
		}
		require.True(t, inStep, "pieces %v", at)
	}
}

// The patterns stop at what they may read, whatever the paths repeat, and find
// nothing after.
func TestReaderStops(t *testing.T) {
	const most = 1 << 20
	short := terms(t)[slices.IndexFunc(terms(t), func(m term) bool { return m.isShort() && !m.isAge() })].text
	for i, unit := range []string{"a", "a ", "Ab", "%20", "\uFDFA", "x" + short + "\uFDFA%20"} {
		var r reader
		r.left.Store(most)
		path := strings.Repeat(unit, 3000/len(unit))
		for r.left.Load() >= 0 {
			require.False(t, r.isBanned(path), "unit %d", i)
		}
		require.Greater(t, r.left.Load(), int64(-3*33*len(path)), "unit %d: it stops at the form that is too much", i)
		require.False(t, r.isBanned("Holiday "+short), "unit %d", i)
	}
}

// Of 40 torrents of 5,000 files named at random, no more are refused than
// here; one such file refuses its torrent.
func TestBannedIdentifiers(t *testing.T) {
	const upper, lower, digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz", "0123456789"
	for _, x := range []struct {
		name, alphabet string
		length, most   int
	}{
		{"base62", upper + lower + digits, 22, 0},
		{"base36", lower + digits, 32, 1},
		{"base32", upper + "234567", 32, 0},
		{"hex", digits + "abcdef", 32, 0},
		// "-" and "_" fence words off in these, as they do in names.
		{"11-character ids", upper + lower + digits + "-_", 11, 3},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(48, uint64(x.length)))
			refused := 0
			for range 40 {
				files := make([]File, 5000)
				for i := range files {
					name := make([]byte, x.length)
					for j := range name {
						name[j] = x.alphabet[r.IntN(len(x.alphabet))]
					}
					files[i].Path = string(name) + ".jpg"
				}
				if Judge("Holiday 2020", files).Reason() == Banned {
					refused++
				}
			}
			require.LessOrEqual(t, refused, x.most)
		})
	}
}

// bannedDigests are the digests of what IsBanned matches at each version, the
// first at version 1. A released one never changes.
var bannedDigests = []string{
	"0c304b238dd4b6a38f0b6ec52fc72f9e57cdc406767362fa8a4f7c1429295d0a",
}

func TestBannedVersion(t *testing.T) {
	require.Len(t, bannedDigests, BannedVersion)
	require.Equal(t, bannedDigests[BannedVersion-1], bannedDigest(t),
		"IsBanned matches other names, by a change here or by a new version of Unicode: raise BannedVersion and add the digest, keeping the others")
}

// bannedDigest is a hash of the pattern, of what every rune is to IsBanned, and
// of its verdicts on made-up names, which depend on the code around the two.
func bannedDigest(t *testing.T) string {
	h := sha256.New()
	for _, p := range []*regexp.Regexp{roughly, bannedLong, bannedShort} {
		h.Write([]byte(p.String()))
	}
	for r := range unicode.MaxRune + 1 {
		h.Write(fmt.Appendln(nil, unadorned(string(r)), unicode.IsLetter(r), unicode.IsNumber(r)))
	}
	for _, name := range digestNames(terms(t)) {
		h.Write(fmt.Appendln(nil, IsBanned(name)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// digestNames are the terms between characters of every kind, in percent
// escapes, with their letters set apart in every way, and put together at
// random.
func digestNames(all []term) []string {
	var names []string
	beside := []string{"", "q", "Q", "QQ", "Qq", "7", "20", "q7", "7q", "q20", "20q", "\u00bd", " ", "-", "q ", " q", "7 ", " 7", "%20", "%5b", "%C3%A9", "%zz", "\u0416"}
	for _, m := range all {
		for _, before := range beside {
			for _, after := range beside {
				names = append(names, before+m.text+after, before+camel(m.text)+after, before+strings.ToUpper(m.text)+after)
			}
		}
		wide := url.PathEscape(fullWidth(m.text))
		names = append(names, wide, strings.ToLower(wide), url.PathEscape(apart(m.text, " ")), apart(m.text, ".")+"%20x", fullWidth("Old"+camel(m.text)))
		letters := strings.ReplaceAll(m.text, " ", "")
		for at := range 1 << min(len(letters)-1, 6) {
			for _, sep := range []string{" ", " - "} {
				s := broken(letters, sep, at)
				names = append(names, s, "q "+s, "7 "+s+" 7", s+" q")
			}
		}
	}
	r := rand.New(rand.NewPCG(4, 8))
	pick := func(of ...string) string { return of[r.IntN(len(of))] }
	for range 20_000 {
		var b strings.Builder
		for range 1 + r.IntN(4) {
			s := all[r.IntN(len(all))].text
			b.WriteString(pick(s, s, leet.Replace(s), symbols.Replace(s), cyrillic.Replace(s), "Holiday", "x", "2020", "7"))
			b.WriteString(pick("", "", " ", ".", "-", " - ", "s", "7", "\u200b"))
		}
		names = append(names, b.String())
	}
	return names
}

// broken puts sep after the first letter for bit 0 of at, after the second for
// bit 1 and so on.
func broken(letters, sep string, at int) string {
	var b strings.Builder
	for i, r := range letters {
		if i > 0 && at>>(i-1)&1 == 1 {
			b.WriteString(sep)
		}
		b.WriteRune(r)
	}
	return b.String()
}

func TestBannedOrdinary(t *testing.T) {
	for _, name := range []string{
		"Pedro Paramo (2024) 1080p",
		"The Pedometer Diaries S01",
		"Children of Men 2006 1080p BluRay",
		"Child's Play (1988)",
		"Yo-Yo Ma - Six Evolutions [FLAC]",
		"12 Years a Slave 2013",
		"17 Again (2009)",
		"The Young Victoria 2009",
		"Kidding S01E01 720p",
		"Under the Skin (2013)",
		"Season 2/Show S02E17 You Only Live Once.mkv",
		"S.W.A.T. S01E02 1080p",
		"A B C Murders 2018 5.1 DTS",
		"Oceans 8 2018 2160p",
		"Se7en 1995 1080p x265 10bit",
		"Album 2020 [24-96] 16B 44kHz",
		"P!nk - Beautiful Trauma (2017) [FLAC]",
		"A$AP Rocky & Tyler, the Creator - Live @ Home",
		"Boyz n the Hood (1991) 1080p",
		"Spider-Man - Far From Home + Extras",
		"X-Men '97 S01E10 / Season 1",
		"The%20Holiday%202006%201080p%20BluRay",
		"Blink-182/01 - Mutt.mp3",
		"YoungSheldon.S01E02.HDRip/ChildrenOfMen.1080p.BluRay",
		"\uff2e\uff45\uff4f\uff4e \uff27\uff45\uff4e\uff45\uff53\uff49\uff53 01",
		"\u0421\u0435\u043c\u043d\u0430\u0434\u0446\u0430\u0442\u044c \u043c\u0433\u043d\u043e\u0432\u0435\u043d\u0438\u0439 \u0432\u0435\u0441\u043d\u044b 1973",
	} {
		require.False(t, IsBanned(name), name)
	}
}
