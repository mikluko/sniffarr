### Changed

- The `adult` rule rejects more studios, sites and genre words, and Russian words.
- The `adult` rule takes a torrent by its file paths only when more than half of its video files match.
- A stored release the `adult` rule takes by its name or stored file paths gets kind `adult` at the first start, and no longer shows in search results or gets probed.
- A background probe takes only a release matched on TMDB.
- A release of kind `adult` no longer counts for its movie or series: the title page, the peer counts, the tops and the title search leave it out.

### Fixed

- The `adult` rule no longer rejects a name for one word alone where ordinary films and series have that word in their titles too.
- The `adult` rule refuses a shared site's name beside a date in the forms releases write one, or as an opening tag, and the genre's tag beside such a date; a year alone stays no date.
