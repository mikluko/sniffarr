// Package names is sarak.sh/mikluko/libarr/names under sniffarr's own import
// path.
package names

import "sarak.sh/mikluko/libarr/names"

// Kinds Parse can tell.
const (
	Series = names.Series
	Movie  = names.Movie
)

// Qualities Parse can tell.
const (
	Quality2160p = names.Quality2160p
	Quality1080p = names.Quality1080p
	Quality720p  = names.Quality720p
	QualitySD    = names.QualitySD
)

type (
	// Parsed is what a name says.
	Parsed = names.Parsed
	// Hit is a feature of a name and the fragment of the name that gave it.
	Hit = names.Hit
)

// The functions and the list of libarr's names, documented there.
var (
	Qualities = names.Qualities
	Parse     = names.Parse
	Source    = names.Source
	Explain   = names.Explain
	InDigits  = names.InDigits
	Titles    = names.Titles
	Fallback  = names.Fallback
)
