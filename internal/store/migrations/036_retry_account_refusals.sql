UPDATE torrent_releases SET classified_at = NULL, classify_error = NULL
WHERE classify_error LIKE 'typesafe: %'
  AND classify_error NOT LIKE 'typesafe: 400%'
  AND classify_error NOT LIKE 'typesafe: 413%'
  AND classify_error NOT LIKE 'typesafe: 422%';
