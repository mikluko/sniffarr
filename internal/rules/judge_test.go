package rules_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
)

func TestJudgeTooLong(t *testing.T) {
	banned := rulestest.BannedName()
	padded := func(s string, size int) string { return s + strings.Repeat("a", size-len(s)) }
	paths := func(size int) []rules.File {
		files := slices.Repeat([]rules.File{{Path: strings.Repeat("a", 1024)}}, size/1024)
		return append(files, rules.File{Path: strings.Repeat("a", size%1024)})
	}
	longest, files := rulestest.Longest()
	path := func(p string) []rules.File { return []rules.File{{Path: "a.mkv"}, {Path: p}} }
	last := len(files) - 1
	longer := slices.Clone(files)
	longer[last].Path = "a" + longer[last].Path
	for name, tt := range map[string]struct {
		name  string
		files []rules.File
		want  rules.Reason
	}{
		"the longest name":                 {padded("", rules.MaxName), nil, rules.Accept},
		"the longest name, its only file":  {padded("", rules.MaxName), []rules.File{{Path: padded("", rules.MaxName)}}, rules.Accept},
		"the longest name, banned":         {padded(banned+" ", rules.MaxName), nil, rules.Banned},
		"a longer name":                    {padded("", rules.MaxName+1), nil, rules.TooLong},
		"a longer name, banned":            {padded(banned+" ", rules.MaxName+1), nil, rules.TooLong},
		"the longest path":                 {"Holiday", path(padded("", rules.MaxName)), rules.Accept},
		"a longer path, banned":            {"Holiday", path(padded(banned+" ", rules.MaxName+1)), rules.TooLong},
		"the most text":                    {"Holiday", paths(rules.MaxText - len("Holiday")), rules.Accept},
		"more text":                        {"Holiday", paths(rules.MaxText - len("Holiday") + 1), rules.TooLong},
		"more text, a banned name":         {banned, paths(rules.MaxText), rules.TooLong},
		"the most to read":                 {longest, files, rules.Accept},
		"more to read":                     {longest, longer, rules.TooLong},
		"more to read, then a banned path": {longest, append(slices.Clone(longer), rules.File{Path: banned}), rules.TooLong},
		"a banned path, then more to read": {longest, append(path(banned), longer...), rules.TooLong},
		"the largest metadata, 16 MiB":     {"Holiday", paths(16 << 20), rules.TooLong},
		"35,265 files of 100 bytes":        {"Holiday", slices.Repeat([]rules.File{{Path: "Season 1/Holiday.2020.S01E01." + strings.Repeat("Name.", 12) + "1080p.mkv"}}, 35265), rules.Accept},
	} {
		t.Run(name, func(t *testing.T) {
			judged := rules.Judge(tt.name, tt.files)
			require.Equal(t, tt.want, judged.Reason())
			if tt.want != rules.Accept {
				require.Equal(t, tt.want, judged.Check(1, nil), "before every other reason")
			}
		})
	}
}

// A verdict stands for the name and files it was reached on, and for no other.
func TestJudgedOn(t *testing.T) {
	files := []rules.File{{Path: "a.mkv", Size: 1}}
	accepted := rules.Judge("Holiday", files)
	require.Equal(t, rules.Accept, accepted.On("Holiday", files).Reason())
	require.Equal(t, rules.Banned, accepted.On(rulestest.BannedName(), files).Reason())
	require.Equal(t, rules.Banned, accepted.On("Holiday", append(files, rules.File{Path: rulestest.BannedName()})).Reason())
	require.Equal(t, rules.Banned, rules.Judged{}.On(rulestest.BannedName(), nil).Reason())
	require.Equal(t, rules.Accept, rules.Judge(rulestest.BannedName(), nil).On("Holiday", files).Reason())
}
