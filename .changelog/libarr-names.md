### Changed

- A release named like `[Group] Title - 09` or `Cap.104` gets its episode number.
- A release marked `EP13`, `Sezon 2` or `1x6` is taken for a series.
- A release stored before this version keeps its season, episode and title key.

### Fixed

- A resolution or source tag ahead of an anime title, as in `[Group][1080p] Title - 09` or `[Group][BD] Title - 09`, no longer stops the title from being found on TMDB.
- A site or a `【…】` tag ahead of a title, as in `www.site.org - Title`, is left out of the title.
- A `/` inside brackets no longer splits a release name into titles.
