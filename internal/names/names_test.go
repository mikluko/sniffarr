package names

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A resolution tag ahead of an anime title stays out of its key; Titles
// keeps it, and Fallback gives the title without it.
func TestAnimeTagAheadOfTitle(t *testing.T) {
	const name = "[G][1080p] Moon Garden - 09"
	require.Equal(t, Parsed{Kind: Series, Key: "s:moon garden", Episode: 9, Quality: Quality1080p}, Parse(name))
	require.Equal(t, []string{"1080p] Moon Garden"}, Titles(name))
	titles, years := Fallback(name)
	require.Equal(t, []string{"Moon Garden"}, titles)
	require.Empty(t, years)
}
