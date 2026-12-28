package rules

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rot13"
)

const (
	mib = 1 << 20
	gib = 1 << 30
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name  string
		size  int64
		files []File
		want  Reason
	}{
		{"Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HDR.HEVC.Atmos-FGT", 60 * gib, []File{
			{"Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HDR.HEVC.Atmos-FGT.mkv", 60 * gib},
			{"Sample/sample.mkv", 50 * mib},
		}, Accept},
		{"Severance.S02.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb", 30 * gib, []File{
			{"Severance.S02E01.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb.mkv", 3 * gib},
			{"Severance.S02E02.1080p.ATVP.WEB-DL.DDP5.1.H.264-NTb.mkv", 3 * gib},
		}, Accept},
		{"Pink Floyd - The Dark Side Of The Moon (1973) [FLAC 24-96]", 900 * mib, []File{
			{"01 - Speak to Me.flac", 60 * mib},
			{"02 - Breathe.flac", 120 * mib},
			{"folder.jpg", 2 * mib},
			{"log.txt", 1024},
		}, Accept},
		{rot13.String("Oenmmref.24.03.15.Fbzr.Fprar.KKK.1080c.ZC4-JEO"), 2 * gib, []File{{rot13.String("oenmmref.24.03.15.zc4"), 2 * gib}}, Adult},
		{"[FHD] ABCD-123 Uncensored", 4 * gib, []File{{"ABCD-123.mp4", 4 * gib}}, Adult},
		{"Hot Collection", 4 * gib, []File{{"FC2-PPV-1234567/video.mp4", 4 * gib}}, Adult},
		{"Cyberpunk 2077 [FitGirl Repack]", 70 * gib, []File{{"setup.exe", 5 * mib}, {"fg-01.bin", 70 * gib}}, Software},
		{"Adobe Photoshop 2024 v25.0.1 Portable", 3 * gib, []File{{"Photoshop.exe", 3 * gib}}, Software},
		{"Ubuntu 24.04 Desktop", 6 * gib, []File{{"ubuntu-24.04-desktop-amd64.iso", 6 * gib}}, Software},
		{"Windows 11 23H2 x64 English", 6 * gib, []File{{"Win11_23H2_English_x64.iso", 6 * gib}}, Software},
		{"Blade.Runner.1982.Final.Cut.BD50", 46 * gib, []File{{"Blade.Runner.1982.Final.Cut.iso", 46 * gib}}, Accept},
		{"Amelie (2001)", 8 * gib, []File{{"Amelie.2001.DVD9.PAL.iso", 8 * gib}}, Accept},
		{"Sex.Education.S04.1080p.NF.WEB-DL.DDP5.1.x264", 20 * gib, []File{{"Sex.Education.S04E01.1080p.NF.WEB-DL.mkv", 2 * gib}}, Accept},
		{"Sex and the City (1998-2004) Complete Series", 60 * gib, []File{{"Season 1/Sex and the City S01E01.mkv", gib}}, Accept},
		{"The Nude Bomb (1980) 1080p BluRay", 8 * gib, []File{{"The.Nude.Bomb.1980.1080p.BluRay.mkv", 8 * gib}}, Accept},
		{"Radiohead - In Rainbows (2007) [FLAC]", 300 * mib, []File{{"03 - Nude.flac", 60 * mib}, {"01 - 15 Step.flac", 60 * mib}}, Accept},
		{"Some Game", 20 * gib, []File{{"game/data.bin", 20 * gib}, {"intro.mp4", 100 * mib}}, Software},
		{"Brandon Sanderson - Collection", 2 * gib, []File{{"Mistborn.epub", gib}, {"Elantris.pdf", gib}}, Book},
		{"Marvel Comics 2023", 500 * mib, []File{{"Spider-Man 001.cbz", 500 * mib}}, Book},
		{"Udemy - Complete Python Bootcamp", 10 * gib, []File{{"01 Intro.mp4", 10 * gib}}, Course},
		{"Masterclass Gordon Ramsay Teaches Cooking", 5 * gib, []File{{"lesson01.mp4", 5 * gib}}, Course},
		{"Short.Film.2023.720p.WEB-DL", 40 * mib, []File{{"Short.Film.2023.720p.WEB-DL.mkv", 40 * mib}}, Small},
		{"Wallpapers 4K", 2 * gib, []File{{"001.jpg", gib}, {"002.png", gib}}, NoMedia},
		{"Interstellar.2014.1080p.BluRay.x264.mkv", 10 * gib, nil, Accept},
		{"Анаболики", 10 * gib, []File{{"Анаболики.mkv", 10 * gib}}, Accept},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, Judge(tt.name, tt.files).Check(tt.size, nil))
		})
	}
}

func TestCheckScripts(t *testing.T) {
	greek, err := ParseScripts("Latin,Cyrillic,Greek")
	require.NoError(t, err)
	tests := []struct {
		name    string
		scripts Scripts
		want    Reason
	}{
		{"Мандалорец.S03.WEB-DL.Rus", nil, Accept},
		{"Amélie.2001.BDRip", nil, Accept},
		{"【4K】Movie.2020", nil, Accept},
		{"Movie.2020 🎬 ★", nil, Accept},
		{"進撃の巨人 S04", nil, Script},
		{"مسلسل.الحلقة.5", nil, Script},
		{"Ελληνικά", nil, Script},
		{"Ελληνικά", greek, Accept},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := []File{{"Sample/外国語.srt", mib}, {"video.mkv", gib}}
			require.Equal(t, tt.want, Judge(tt.name, files).Check(gib, tt.scripts))
		})
	}
}

func TestParseScripts(t *testing.T) {
	s, err := ParseScripts("")
	require.NoError(t, err)
	require.Equal(t, Scripts{unicode.Latin, unicode.Cyrillic}, s, "the empty list is DefaultScripts")
	s, err = ParseScripts("Latin, Greek")
	require.NoError(t, err)
	require.Equal(t, Scripts{unicode.Latin, unicode.Greek}, s)
	_, err = ParseScripts("Latin,Klingon")
	require.EqualError(t, err, `unknown script "Klingon"`)
}

// wider are names the adult rule takes by its sites, studios, genre words and
// Russian words, encoded as the rule's words are.
var wider = slices.Concat(
	strings.Split(rot13.String("AnhtuglNzrevpn|Anhtugl.Nzrevpn|anhtugl_nzrevpn_ie|RivyNatry|QbepryPyho|Qbepry.Pyho|ZrgNegK|urter-neg|WnpdhvrRgZvpury|WnpdhvrRgZvpuryGI|Wnpdhvr.Rg.Zvpury.GI|pungheongr|1cbaqb|Gbxlb-Ubg|OybjWbof|ehffxbr cbeab"), "|"),
	strings.Split(rot13.String("CbeaUhoCerzvhz|Cbeauho.pbz|kivqrbf.pbz|kunzfgre.pbz|kakk.pbz|lbhcbea.pbz|erqghor.pbz"), "|"),
	strings.Split(rot13.Cyrillic("Яюаэгер|Яюаэюърбвшэуш|Агббъюх яюаэю|яюаэю аюышъш|ЬЦЬ|Уыгсюъшщ ьшэхв|ъгэшышэугб|Уагяяютгер"), "|"),
)

func TestCheckAdultWider(t *testing.T) {
	for i, term := range wider {
		name := "Holiday." + term + ".2020.1080p"
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			require.Equal(t, Adult, Judge(name, []File{{name + ".mkv", gib}}).Check(gib, nil), "in the name")
			require.Equal(t, Adult, Judge("Holiday", []File{{name + "/video.mkv", gib}}).Check(gib, nil), "in a file path")
		})
	}
}

// adultInContext are names with a word ordinary titles have too, each beside
// what only adult releases write, encoded as the rule's words are.
var adultInContext = strings.Split(rot13.String(rot13.Cyrillic(
	"Ivkra.pbz|Oynpxrq.24.03.15.Fbzr.Fprar|ghful 24 03 15|[BaylSnaf] Fbzr Zbqry|[Uragnv] Fbzr Gvgyr|"+
		"Fvgr.24.03.15.Fbzr.Fprar.KKK.1080c.ZC4|fvgr 24 03 15 kkk|Fvgr.2024.03.15.Fbzr.Fprar.KKK|"+
		"Fbzr.Fprar.2024.03.15.KKK|Fbzr Fprar 15-03-2024 KKK|Fbzr Fprar (24-03-15) KKK|N Cbea Cnebql|Svefg Nany Frk|"+
		"BaylSnaf Fbzr Zbqry FvgrEvc|Oenmmref Uneq Nany|Uragnv KKK|ZVYS Nany|рэрымэюх яюаэю|рэрымэлщ бхъб")), "|")

// A shared site's name beside a date in the forms releases write one, or as
// an opening tag, is how adult releases write it; encoded as the rule's
// words are.
func TestSharedSiteBeforeADateOrInAnOpeningTagIsRejected(t *testing.T) {
	for _, name := range []string{
		rot13.String("Oynpxrq.2024.03.15.Fbzr.Fprar.1080c"),
		rot13.String("Ivkra 2024-03-15 Fbzr Fprar 1080c"),
		rot13.String("Ghful - 15.03.2024 - Fbzr Fprar"),
		rot13.String("Oenmmref (24.03.15) Fbzr Fprar"),
		rot13.String("BaylSnaf [24-03-15] Fbzr Zbqry"),
		rot13.String("[Oynpxrq] Fbzr Fprar 1080c"),
		rot13.String("[Ivkra] Fbzr Fprar 1080c"),
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, Adult, Judge(name, []File{{"video.mp4", gib}}).Check(gib, nil))
		})
	}
}

// A source, format or quality tag before a year, or a code that is an
// ordinary work's title, is no adult code: scene releases and such titles
// are accepted.
func TestCheckTagBeforeYearAndTitleCodeAreAccepted(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files []File
	}{
		{"Artist-Album-WEB-2023", []File{{"01 - First.flac", 60 * mib}, {"02 - Second.flac", 60 * mib}}},
		{"Artist-Album-FLAC-2016", []File{{"01 - First.flac", 60 * mib}, {"02 - Second.flac", 60 * mib}}},
		{"Some.Film.DVDRIP-2008", []File{{"Some.Film.DVDRIP-2008.mkv", 2 * gib}}},
		{"Some.Film.WEBRIP-2021.1080p", []File{{"Some.Film.WEBRIP-2021.1080p.mkv", 2 * gib}}},
		{"Some.Film.HDRIP-2009", []File{{"Some.Film.HDRIP-2009.mkv", 2 * gib}}},
		{"Some.Film.BDRIP-2010", []File{{"Some.Film.BDRIP-2010.mkv", 2 * gib}}},
		{"Some.Show.HDTV-2012.720p", []File{{"Some.Show.HDTV-2012.720p.mkv", 2 * gib}}},
		{"Some.Film.CAM-2024", []File{{"Some.Film.CAM-2024.mkv", 2 * gib}}},
		{"SCP-173", []File{{"SCP-173.mkv", 2 * gib}}},
		{"SCP-096.2020.1080p.WEB-DL", []File{{"SCP-096.2020.1080p.WEB-DL.mkv", 2 * gib}}},
		{"SCP-087.2012.720p.WEB-DL", []File{{"SCP-087.2012.720p.WEB-DL.mkv", 2 * gib}}},
		{"THX-1138.1971.1080p.BluRay", []File{{"THX-1138.1971.1080p.BluRay.mkv", 2 * gib}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, Accept, Judge(tt.name, tt.files).Check(2*gib, nil))
		})
	}
}

// Other works of the series whose entries are titles of ordinary works are
// no adult code: any of the series' numbers is a title, not a code.
func TestOtherSCPWorksInCodeShapeAreAccepted(t *testing.T) {
	for _, name := range []string{"SCP-049", "SCP-682", "SCP-3008"} {
		t.Run(name, func(t *testing.T) {
			files := []File{{name + ".mkv", 2 * gib}}
			require.Equal(t, Accept, Judge(name, files).Check(2*gib, nil))
		})
	}
}

// Other source and format tags before a year are no adult code either: any
// letters before a year are a tag of the release, not a code.
func TestOtherSceneSourceTagsBeforeAYearAreAccepted(t *testing.T) {
	for _, name := range []string{"Some.Film.WEBDL-2023", "Some.Film.DVBRIP-2023", "Some.Film.UHD-2023"} {
		t.Run(name, func(t *testing.T) {
			files := []File{{name + ".mkv", 2 * gib}}
			require.Equal(t, Accept, Judge(name, files).Check(2*gib, nil))
		})
	}
}

// The genre's tag after a date counts with more words after it, as the
// pattern matches and the docs say: such a name is refused.
func TestGenreTagAfterADateNotAtEndOfNameIsRefused(t *testing.T) {
	name := rot13.String("24.03.15 KKK 720p")
	files := []File{{"a.mkv", 2 * gib}}
	require.Equal(t, Adult, Judge(name, files).Check(2*gib, nil))
}

// A code's digits are a year only when there are exactly four of them: five
// that end in one are a code like any other.
func TestFiveDigitCodeEndingInYearIsStillRefused(t *testing.T) {
	for _, name := range []string{"Some.Release.ABCD-12023", "Some.Release.ABCD-91999"} {
		t.Run(name, func(t *testing.T) {
			files := []File{{name + ".mkv", 2 * gib}}
			require.Equal(t, Adult, Judge(name, files).Check(2*gib, nil))
		})
	}
}

// What the exemptions stop short of: a year before 1900 or after 2099, a
// number that only starts like a year or is longer than the SCP series', and a
// code beside an exempt one.
func TestCodeAtTheEdgeOfAnExemptionIsRefused(t *testing.T) {
	for _, name := range []string{
		"Some.Release.ABC-1899",
		"Some.Release.ABC-2100",
		"Some.Release.ABC-20231",
		"SCP-12345",
		"WEB-2023 ABCD-123",
		"SCP-173 ABCD-123",
	} {
		t.Run(name, func(t *testing.T) {
			files := []File{{name + ".mkv", 2 * gib}}
			require.Equal(t, Adult, Judge(name, files).Check(2*gib, nil))
		})
	}
}

func TestCheckAdultInContext(t *testing.T) {
	for i, name := range adultInContext {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			require.Equal(t, Adult, Judge(name, []File{{"video.mp4", gib}}).Check(gib, nil))
		})
	}
}

func TestSeriesWithRussianEpisodeTitleIsAccepted(t *testing.T) {
	name := "Южный Парк / South Park / Сезон: 1 / Серии: 1-13 из 13 (1997) WEB-DL 1080p"
	files := []File{{"South Park/Сезон 1/01. Картман и " + rot13.Cyrillic("рэрымэлщ") + " зонд.mkv", gib}}
	require.Equal(t, Accept, Judge(name, files).Check(gib, nil))
}

func TestCheckAdultPaths(t *testing.T) {
	word, code, site := rot13.String("tnatonat"), "ABCD-123", rot13.String("cbeauho.pbz")
	paths := func(paths ...string) (files []File) {
		for _, p := range paths {
			files = append(files, File{p, gib})
		}
		return files
	}
	for _, tt := range []struct {
		name  string
		files []File
		want  Reason
	}{
		{"an episode's title", paths("Show/01. Pilot.mkv", "Show/02. The "+word+".mkv", "Show/03. Finale.mkv"), Accept},
		{"a code in an episode's title", paths("Show/01. Pilot.mkv", "Show/02. "+code+".mkv", "Show/03. Finale.mkv"), Accept},
		{"a sample", paths("Film.mkv", "Sample/"+word+".mkv"), Accept},
		{"a site's advertisement", paths("Film.mkv", site+".mp4"), Accept},
		{"half of the videos", paths("1.mkv", "2.mkv", word+" 3.mkv", word+" 4.mkv"), Accept},
		{"more than half of the videos", paths("1.mkv", word+" 2.mkv", code+".mkv"), Adult},
		{"a folder of all videos", paths(word+"/1.mkv", word+"/2.mkv", word+"/3.mkv"), Adult},
		{"a folder of one video in three", paths(word+"/1.mkv", "2.mkv", "3.mkv"), Accept},
		{"files that are no video", paths("Film.mkv", site+".txt", site+".url", word+".jpg"), Accept},
		{"the only video", paths("cover.jpg", "readme.txt", word+".mkv"), Adult},
		{"the folder of the only video", paths(code+"/video.mkv", "cover.jpg"), Adult},
		{"a disc image of a DVD", paths(word + " DVD.iso"), Adult},
		{"no video", paths(word+"/01.flac", word+"/02.flac"), Accept},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, Judge("Holiday", tt.files).Check(10*gib, nil))
		})
	}
	require.Equal(t, Adult, Judge("Holiday "+word, paths("1.mkv", "2.mkv")).Check(2*gib, nil), "the name by itself")
}

// Ordinary films, series and albums, those that come close to the adult
// rule's words among them, and documentaries and news that name a site or a
// studio.
func TestCheckOrdinaryTitles(t *testing.T) {
	for _, name := range []string{
		"Money.Shot.The." + rot13.String("Cbeauho") + ".Story.2023.1080p.NF.WEB-DL",
		"Marc." + rot13.String("QbePry") + ".Portrait.2019.WEB-DL",
		"Affaire." + rot13.String("Wnpdhvr.Rg.Zvpury") + ".2022.720p.WEB-DL",
		"The.Rise.of." + rot13.String("Kivqrbf") + ".2021.WEB-DL",
		rot13.String("Kunzfgre") + ".and.the.EU.2024.720p.WEB-DL",
		rot13.String("Kakk") + ".in.Court.2024.720p.WEB-DL",
		rot13.String("LbhCbea") + ".and.the.Law.2023.720p.WEB-DL",
		rot13.String("ErqGhor") + ".Years.2020.720p.WEB-DL",
		"Zack.and.Miri.Make.a." + rot13.String("Cbeab") + ".2008.1080p.BluRay.x264",
		"Inside.Deep.Throat.2005.DVDRip",
		rot13.String("Rivy.Natry") + ".2009.720p.BluRay",
		rot13.String("Qvtvgny.Cynltebhaq") + ".2019.WEB-DL",
		rot13.String("Gbxlb.Ubg") + ".Nights.2017.1080p.WEB-DL",
		"South.Park.S01E01.Cartman.Gets.an." + rot13.String("Nany") + ".Probe.1080p.BluRay",
		"Южный Парк S01E01 Картман и " + rot13.Cyrillic("рэрымэлщ") + " зонд / Cartman Gets an " + rot13.String("Nany") + " Probe (1997) WEB-DL",
		"HK." + rot13.String("Uragnv") + ".Kamen.2013.1080p.BluRay",
		rot13.Cyrillic("Ехэврщ") + " Камен / " + rot13.String("Uragnv") + " Kamen (2013) BDRip 1080p",
		rot13.String("Ivkra") + ".S01E01.1080p.WEB-DL",
		rot13.String("Ivkra") + ".S02.2016.1080p.WEB-DL",
		"The.Cunning.Little." + rot13.String("Ivkra") + ".2003.DVDRip",
		"The.Rise.of." + rot13.String("BaylSnaf") + ".2021.1080p.WEB-DL",
		rot13.String("Oenmmref.naq.gur.Cbea") + ".Business.2019.WEB-DL",
		rot13.String("Oynpxrq") + ".Out.2012.1080p.WEB-DL",
		"After." + rot13.String("Cbea") + ".Ends.2012.1080p.WEB-DL",
		"После " + rot13.Cyrillic("яюаэю") + " / After " + rot13.String("Cbea") + " Ends (2012) WEB-DL",
		rot13.String("ZVYS") + ".2018.1080p.NF.WEB-DL",
		rot13.String("ZVYS") + ".Manor.S01E01.1080p.WEB-DL",
		rot13.String("kKk") + ".2002.1080p.BluRay.x264",
		rot13.String("KKK") + ".1080p.BluRay.x264",
		rot13.String("kKk") + ".Return.of.Xander.Cage.2017.2160p.WEB-DL",
		"Три икса / " + rot13.String("kKk") + " (2002) BDRip 1080p",
		"Три.икса." + rot13.String("KKK") + ".BDRip.1080p",
		"NFL.Super.Bowl." + rot13.String("KKK") + ".DVDRip.x264",
		"WWE.WrestleMania." + rot13.String("KKK") + ".1080p.WEB.h264",
		"The.X-Files.S01E02.Deep.Throat.1080p.BluRay",
		"The.X-Files.S01E02." + rot13.String("Qrrcguebng") + ".1080p.BluRay",
		"Blow.2001.1080p.BluRay",
		"Cream.Pie.Wars.2004.DVDRip",
		"Threesome.1994.1080p.BluRay",
		"Orgy.of.the.Dead.1965.BDRip",
		"Kinky.Boots.2005.1080p.BluRay",
		"Babes.2024.1080p.WEB-DL",
		"Wicked.2024.2160p.WEB-DL",
		"Private.Parts.1997.1080p.BluRay",
		"The.People.vs.Larry.Flynt.1996.1080p.BluRay",
		"Sweet.Home.Alabama.2002.1080p.BluRay",
		"Lou Reed - New Sensations (1984) [FLAC]",
		"Art.of.the.Devil.2004.DVDRip",
		"Анализируй это / Analyze This (1999) BDRip 1080p",
		"Групповой портрет с дамой (1977) DVDRip",
		"Жмурки (2005) BDRip 1080p",
		"Миньоны / Minions (2015) WEB-DL 1080p",
		"Мажор / Сезон: 1 / Серии: 1-12 из 12 (2014) WEB-DLRip",
		"Камчатка / Kamchatka (2002) DVDRip",
		"Старик Хоттабыч / Трах-тибидох (1956) DVDRip",
		"Дрожь земли / Tremors (1990) BDRip",
		rot13.Cyrillic("Яюаэю") + "граф (2001) DVDRip",
		"Зак и Мири снимают " + rot13.Cyrillic("яюаэю") + " (2008) BDRip 1080p",
		rot13.Cyrillic("Яюаэюдшымьл") + " - Дорогие люди (2015) [FLAC]",
		"Пока не " + rot13.Cyrillic("ьшэхв") + " ночь (2011) WEB-DL",
		"Убийцы вампирш-лесбиянок (2009) BDRip",
		"Служебный роман (1977) BDRip 720p",
		"Свингеры / Swingers (1996) WEB-DL",
		"The.Late.Show.with.Stephen.Colbert.2024.03.15.1080p.WEB-DL",
		"The.Daily.Show.2024-03-15.1080p.WEB-DL",
		"60.Minutes.2024.03.15.1080p.WEB-DL",
		"PBS.Newshour.2024.03.15.1080p.WEB-DL",
		"Jeopardy.2024.03.15.1080p.WEB-DL",
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, Accept, Judge(name, []File{{name + ".mkv", gib}}).Check(gib, nil))
		})
	}
}
