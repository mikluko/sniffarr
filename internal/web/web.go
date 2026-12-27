// Package web serves the web UI as a client of the browse API: the home
// page, the search of movies and series, a movie's or series' page with its
// releases, the torrents, the tops, a release's card, and the store's
// counts. It authenticates nobody; that is left to a proxy in front of it.
package web

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	libui "sarak.sh/mikluko/libarr/ui"
	libversion "sarak.sh/mikluko/libarr/version"
	sniffarrv1 "sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1"
	"sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1/sniffarrv1connect"
	"sarak.sh/mikluko/sniffarr/internal/audio"
	"sarak.sh/mikluko/sniffarr/internal/container"
	"sarak.sh/mikluko/sniffarr/internal/latest"
	"sarak.sh/mikluko/sniffarr/internal/names"
	"sarak.sh/mikluko/sniffarr/internal/ui"
	"sarak.sh/mikluko/sniffarr/internal/version"
)

// TokenHeader carries the access token of the signed-in person, as
// oauth2-proxy passes it on.
const TokenHeader = "X-Forwarded-Access-Token"

// PageSize is how many rows a page of torrents or releases lists.
const PageSize = 50

// cardFiles is how many files a card lists until all are asked for.
const cardFiles = 8

// A top page lists topShown works until all topSize are asked for.
const (
	topShown = 25
	topSize  = 100
)

// infohashLen is the length of a BitTorrent v1 infohash in bytes.
const infohashLen = 20

// Config is what New needs.
type Config struct {
	// Browse is the API every page is read from, with its token.
	Browse sniffarrv1connect.BrowseServiceClient
	// Languages are the API's audio languages in its order, as
	// ObtainSettings returns them; none leaves the voice filters, columns
	// and card rows out of every page. Handler.Apply and Handler.Watch
	// replace them while the UI runs.
	Languages []audio.Language
	// Probes is whether the API probes releases, as ObtainSettings returns
	// it; false leaves the probe button, meter and queue out of every page
	// and answers a request for a probe with 404.
	Probes bool
	// Classifier is whether the API runs the classifier, as
	// ObtainSettings returns it; false leaves its meter and layer out of the
	// data page.
	Classifier bool
	// JournalRetention is how long the API keeps a journal entry, as
	// ObtainSettings returns it; 0 leaves it unsaid. Handler.Apply and
	// Handler.Watch replace it while the UI runs.
	JournalRetention time.Duration
	// Latest is the latest stable release the API knows, as ObtainSettings
	// returns it; zero announces none. Handler.Apply and Handler.Watch
	// replace it while the UI runs.
	Latest latest.Release
	// Notice is how far behind Latest a stable build is before it is
	// announced, as ObtainSettings returns it.
	Notice version.Policy
	// UILanguages are the UI's languages in the switcher's order, the
	// default first; none is ui.DefaultLanguages.
	UILanguages []string
	// Locales tells the locale of the person an access token was issued to;
	// when nil, the language is only the one picked on the page.
	Locales Locales
	// SeerrURL is the base URL of a Seerr the title and release cards link
	// a matched title to; "" links none.
	SeerrURL string
	// RadarrURL and SonarrURL are the root URLs of the Radarr and Sonarr
	// the title and release cards link a matched movie and series to; ""
	// links none.
	RadarrURL, SonarrURL string
	// Location is the time zone of dates; time.Local when nil.
	Location *time.Location
	// Log discards everything when nil.
	Log *slog.Logger
	// Now is time.Now when nil.
	Now func() time.Time
}

// Locales looks up locales by access token.
type Locales interface {
	Locale(ctx context.Context, token string) (string, error)
}

type server struct {
	cfg Config
	ui  *ui.Renderer
	cur atomic.Pointer[current]
}

// current is the Settings the pages show with the tags of their languages.
type current struct {
	Settings
	tags []string
}

// settings is what the pages show now; a request reads it once.
func (s *server) settings() *current { return s.cur.Load() }

// Handler is the UI's http.Handler, whose Settings can change while it
// serves.
type Handler struct {
	http.Handler
	s *server
}

// Apply makes every page requested from now on show settings.
func (h *Handler) Apply(settings Settings) {
	h.s.cur.Store(&current{Settings: settings, tags: audio.Tags(settings.Languages)})
}

// New returns the UI's handler, showing the Settings of cfg, every response
// naming the build in its Server header.
func New(cfg Config) (*Handler, error) {
	r, err := ui.New()
	if err != nil {
		return nil, err
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	if len(cfg.UILanguages) == 0 {
		cfg.UILanguages = ui.DefaultLanguages
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &server{cfg: cfg, ui: r}
	h := &Handler{s: s}
	h.Apply(Settings{Languages: cfg.Languages, Probes: cfg.Probes, Classifier: cfg.Classifier, JournalRetention: cfg.JournalRetention, Latest: cfg.Latest, Notice: cfg.Notice})
	mux := http.NewServeMux()
	mux.Handle("GET /static/", r.Static())
	mux.Handle("GET /ui/", r.Shared())
	mux.HandleFunc("GET /{$}", s.data)
	mux.HandleFunc("GET /movie/{id}", s.work("movie"))
	mux.HandleFunc("GET /tv/{id}", s.work("series"))
	mux.HandleFunc("GET /torrents", s.torrents)
	mux.HandleFunc("GET /top", s.top)
	mux.HandleFunc("GET /w/{id}", s.redirectWork)
	mux.HandleFunc("GET /top/w/{id}", s.redirectWork)
	mux.HandleFunc("GET /t/{infohash}", s.torrent)
	mux.HandleFunc("GET /t/{infohash}/journal", s.journal)
	cop := http.NewCrossOriginProtection()
	mux.Handle("POST /t/{infohash}/{action}", cop.Handler(http.HandlerFunc(s.requestTorrent)))
	mux.Handle("POST /movie/{id}/{action}", cop.Handler(s.requestWork("movie")))
	mux.Handle("POST /tv/{id}/{action}", cop.Handler(s.requestWork("series")))
	mux.HandleFunc("/", s.notFound)
	h.Handler = libversion.Middleware("sniffarr", mux)
	return h, nil
}

// notFound answers 404 with the page naming the path asked for.
func (s *server) notFound(w http.ResponseWriter, req *http.Request) {
	page := ui.NotFoundPage{Base: s.base(req, s.lang(w, req), ""), Asked: req.URL.Path}
	if err := s.ui.RenderStatus(w, req, "notfound", http.StatusNotFound, page); err != nil {
		s.fail(w, req, "render notfound", err)
	}
}

// locale is the locale of the person whose access token is in TokenHeader,
// or "" when there is none or Locales is nil.
func (s *server) locale(req *http.Request) string {
	token := req.Header.Get(TokenHeader)
	if s.cfg.Locales == nil || token == "" {
		return ""
	}
	l, err := s.cfg.Locales.Locale(req.Context(), token)
	if err != nil {
		s.cfg.Log.WarnContext(req.Context(), "locale", "err", err)
	}
	return l
}

// lang resolves the language of the page, setting the cookie of a pick.
func (s *server) lang(w http.ResponseWriter, req *http.Request) string {
	return libui.Lang(w, req, s.cfg.UILanguages, s.locale)
}

func (s *server) base(req *http.Request, lang, nav string) ui.Base {
	c := s.settings()
	b := s.ui.Base(req, lang, nav, c.tags, libui.Zone(req, s.cfg.Location))
	b.Now = s.cfg.Now()
	b.Langs = s.cfg.UILanguages
	b.Seerr = s.cfg.SeerrURL
	b.Radarr, b.Sonarr = s.cfg.RadarrURL, s.cfg.SonarrURL
	b.Probes, b.Classifier = c.Probes, c.Classifier
	b.JournalRetention = c.JournalRetention
	b.Latest, b.Notice = c.Latest, c.Notice
	return b
}

func (s *server) render(w http.ResponseWriter, req *http.Request, page string, data any) {
	if err := s.ui.Render(w, req, page, data); err != nil {
		s.fail(w, req, "render "+page, err)
	}
}

func (s *server) fail(w http.ResponseWriter, req *http.Request, op string, err error) {
	s.cfg.Log.ErrorContext(req.Context(), op, "err", err)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// The UI's keys of the API's enumerations; a value absent here is "none",
// or for kinds "other".
var (
	kinds = map[sniffarrv1.Kind]string{sniffarrv1.Kind_KIND_UNSPECIFIED: "unknown", sniffarrv1.Kind_KIND_MOVIE: "movie", sniffarrv1.Kind_KIND_SERIES: "series",
		sniffarrv1.Kind_KIND_OTHER: "other"}
	kindLayers = map[sniffarrv1.Layer]string{sniffarrv1.Layer_LAYER_RULES: "rules", sniffarrv1.Layer_LAYER_REUSE: "title_repeat", sniffarrv1.Layer_LAYER_CLASSIFIER: "classifier"}
	sources    = map[sniffarrv1.VideoSource]string{sniffarrv1.VideoSource_VIDEO_SOURCE_DISC_IMAGE: "disc", sniffarrv1.VideoSource_VIDEO_SOURCE_REMUX: "remux",
		sniffarrv1.VideoSource_VIDEO_SOURCE_ENCODE: "rip", sniffarrv1.VideoSource_VIDEO_SOURCE_WEB: "web", sniffarrv1.VideoSource_VIDEO_SOURCE_OTHER: "other"}
	qualities = map[sniffarrv1.Quality]string{sniffarrv1.Quality_QUALITY_2160P: "2160p", sniffarrv1.Quality_QUALITY_1080P: "1080p",
		sniffarrv1.Quality_QUALITY_720P: "720p", sniffarrv1.Quality_QUALITY_SD: "sd"}
	drops = map[sniffarrv1.Rejection]string{sniffarrv1.Rejection_REJECTION_ADULT: "adult", sniffarrv1.Rejection_REJECTION_SOFTWARE: "software",
		sniffarrv1.Rejection_REJECTION_BOOK: "book", sniffarrv1.Rejection_REJECTION_COURSE: "course", sniffarrv1.Rejection_REJECTION_SCRIPT: "script",
		sniffarrv1.Rejection_REJECTION_NO_MEDIA: "filetype", sniffarrv1.Rejection_REJECTION_SMALL: "size",
		sniffarrv1.Rejection_REJECTION_BANNED: "banned", sniffarrv1.Rejection_REJECTION_TOO_LONG: "toolong"}
	discoveries = map[sniffarrv1.Source]string{sniffarrv1.Source_SOURCE_ANNOUNCE: "announce", sniffarrv1.Source_SOURCE_SAMPLE: "sample", sniffarrv1.Source_SOURCE_ARR: "arr", sniffarrv1.Source_SOURCE_TORZNAB: "torznab"}
	sorts       = map[sniffarrv1.Sort]string{sniffarrv1.Sort_SORT_PEERS: "peers", sniffarrv1.Sort_SORT_LAST_SEEN: "last_seen", sniffarrv1.Sort_SORT_SIZE: "size",
		sniffarrv1.Sort_SORT_FIRST_SEEN: "first_seen"}
	windows     = map[sniffarrv1.Window]string{sniffarrv1.Window_WINDOW_DAY: "24h", sniffarrv1.Window_WINDOW_WEEK: "7d", sniffarrv1.Window_WINDOW_MONTH: "30d"}
	voices      = map[sniffarrv1.Voice]string{sniffarrv1.Voice_VOICE_UNSPECIFIED: "any", sniffarrv1.Voice_VOICE_LIKELY: "p50", sniffarrv1.Voice_VOICE_MARKER: "explicit"}
	featureKeys = map[sniffarrv1.Feature]string{sniffarrv1.Feature_FEATURE_CLASSIFIER: "classifier", sniffarrv1.Feature_FEATURE_PROBES: "probes",
		sniffarrv1.Feature_FEATURE_AUDIO: "audio"}
	tmdbMethods = map[sniffarrv1.TMDBLayer]string{sniffarrv1.TMDBLayer_TMDB_LAYER_SEARCH: "search", sniffarrv1.TMDBLayer_TMDB_LAYER_CLASSIFIER: "classifier",
		sniffarrv1.TMDBLayer_TMDB_LAYER_ARR: "arr"}
)

// uiOr returns m's value for k, or def.
func uiOr[K comparable](m map[K]string, k K, def string) string {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

// key returns the key of m whose value is v, or the zero key.
func key[K comparable](m map[K]string, v string) K {
	for k, x := range m {
		if x == v {
			return k
		}
	}
	var zero K
	return zero
}

// tmdbWork is the UI's view of a title's TMDB lookup: nil while unchecked,
// unmatched when nothing matched, else the match.
func tmdbWork(t *sniffarrv1.TMDBWork) *ui.TMDBWork {
	if t == nil {
		return nil
	}
	out := &ui.TMDBWork{State: ui.TMDBUnmatched}
	if t.CheckedAt != nil {
		out.CheckedAt = t.GetCheckedAt().AsTime()
	}
	if t.GetId() == 0 {
		return out
	}
	out.State = ui.TMDBMatched
	out.ID, out.Type, out.IMDbID = t.GetId(), t.GetType(), t.GetImdbId()
	out.Title, out.OriginalTitle, out.Year = t.GetTitle(), t.GetOriginalTitle(), int(t.GetYear())
	out.PosterPath, out.Overview, out.Genres = t.GetPosterPath(), t.GetOverview(), t.GetGenres()
	out.Rating, out.Votes, out.Runtime = t.GetRating(), int(t.GetVotes()), int(t.GetRuntime())
	out.Status, out.Seasons, out.Countries, out.Language = t.GetStatus(), int(t.GetSeasons()), t.GetCountries(), t.GetLanguage()
	out.Method, out.Confidence = tmdbMethods[t.GetLayer()], float64(t.GetConfidence())
	return out
}

// summary is the UI's view of a work, or nil for none.
func summary(w *sniffarrv1.WorkSummary) *ui.WorkSummary {
	if w == nil {
		return nil
	}
	return &ui.WorkSummary{ID: w.GetId(), Kind: uiOr(kinds, w.GetKind(), "movie"), TMDB: tmdbWork(w.GetTmdb()),
		Releases: int(w.GetReleases()), Peers: w.GetPeers(), Rank: int(w.GetRank())}
}

// workAudio is the UI's view of a work's audio summaries.
func workAudio(as []*sniffarrv1.WorkAudio) []ui.WorkAudio {
	var out []ui.WorkAudio
	for _, a := range as {
		out = append(out, ui.WorkAudio{Lang: a.GetLanguage(), Marked: int(a.GetMarked()), Marks: a.GetMarks(), Likely: int(a.GetLikely())})
	}
	return out
}

// audioOf is the UI's view of one audio entry.
func audioOf(a *sniffarrv1.Audio) ui.Audio {
	out := ui.Audio{Lang: a.GetLanguage(), Marker: a.GetMarker(), Mark: a.GetMark()}
	if a.Probability != nil {
		out.Probability = new(float64(a.GetProbability()))
	}
	return out
}

// releaseAudio is the UI's view of a release's audio: the entries of the
// configured languages with a marker or a probability.
func (s *server) releaseAudio(as []*sniffarrv1.Audio) []ui.Audio {
	var out []ui.Audio
	tags := s.settings().tags
	for _, a := range as {
		if slices.Contains(tags, a.GetLanguage()) && (a.GetMarker() || a.Probability != nil) {
			out = append(out, audioOf(a))
		}
	}
	return out
}

// voice reads the voice filter of a page: the language among the
// configured ones, the UI language's by default, and the mode, "any" by
// default and without languages.
func (s *server) voice(q url.Values, lang string) (vl, mode string) {
	vl, mode = q.Get("vl"), q.Get("voice")
	tags := s.settings().tags
	if !slices.Contains(tags, vl) {
		vl = ui.DefaultVoiceLang(tags, lang)
	}
	if vl == "" || !slices.Contains(ui.VoiceModes, mode) {
		mode = "any"
	}
	return vl, mode
}

// apiVoice is the API's voice and language of a filter's.
func apiVoice(vl, mode string) (sniffarrv1.Voice, *string) {
	v := key(voices, mode)
	if v == sniffarrv1.Voice_VOICE_UNSPECIFIED {
		return v, nil
	}
	return v, &vl
}

// oneOf returns v when it is in xs, else "".
func oneOf(v string, xs []string) string {
	if slices.Contains(xs, v) {
		return v
	}
	return ""
}

// size is the size in bytes of a size in GiB as typed, with a point or a
// comma; 0 when it is not a positive number.
func size(gb string) int64 {
	v, err := strconv.ParseFloat(strings.Replace(strings.TrimSpace(gb), ",", ".", 1), 64)
	if err != nil || v <= 0 || math.IsInf(v, 0) {
		return 0
	}
	return int64(math.Min(v*(1<<30), math.MaxInt64))
}

// number is a positive number as typed, or "".
func number(s string) string {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// offset reads the o parameter, 0 when it is not a non-negative number.
func offset(q url.Values) int {
	o, err := strconv.Atoi(q.Get("o"))
	if err != nil || o < 0 {
		return 0
	}
	return o
}

// link is the path with the query of the pairs whose value is set and not
// the default given after it, and the offset unless 0.
func link(path string, offset int, pairs ...string) string {
	v := url.Values{}
	for i := 0; i+2 < len(pairs); i += 3 {
		if x := pairs[i+1]; x != "" && x != pairs[i+2] {
			v.Set(pairs[i], x)
		}
	}
	if offset > 0 {
		v.Set("o", strconv.Itoa(offset))
	}
	if len(v) == 0 {
		return path
	}
	return path + "?" + v.Encode()
}

// pager sets the previous and next page links of a page of shown rows from
// offset among total, by at.
func pager(offset, shown int, total int64, at func(int) string) (prev, next string) {
	if offset > 0 {
		prev = at(max(0, offset-PageSize))
	}
	if int64(offset+shown) < total {
		next = at(offset + PageSize)
	}
	return prev, next
}

// redirectWork sends GET /w/{id} and GET /top/w/{id}, the title pages of
// earlier versions, to the page of the title, or 404 for anything else.
func (s *server) redirectWork(w http.ResponseWriter, req *http.Request) {
	kind, tmdbID, ok := ui.ParseWorkID(req.PathValue("id"))
	if !ok {
		s.notFound(w, req)
		return
	}
	http.Redirect(w, req, ui.WorkPath(kind, tmdbID), http.StatusMovedPermanently)
}

// work serves GET /movie/{id} and GET /tv/{id}: a movie or series, by its
// TMDB id, with its releases under the filters of the query.
func (s *server) work(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		tmdbID, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
		if err != nil || tmdbID <= 0 {
			s.notFound(w, req)
			return
		}
		s.workPage(w, req, ui.WorkID(kind, tmdbID), ui.WorkPath(kind, tmdbID))
	}
}

// workPage renders the title id, the API's, whose page is at path.
func (s *server) workPage(w http.ResponseWriter, req *http.Request, id, path string) {
	qs := req.URL.Query()
	lang := s.lang(w, req)
	title, err := s.cfg.Browse.Title(req.Context(), connect.NewRequest(&sniffarrv1.TitleRequest{Id: id, Lang: lang}))
	if c := connect.CodeOf(err); c == connect.CodeNotFound || c == connect.CodeInvalidArgument {
		s.notFound(w, req)
		return
	}
	if err != nil {
		s.fail(w, req, "title", err)
		return
	}
	t := title.Msg
	sum := summary(t.GetWork())
	r := t.GetRanks()
	page := ui.WorkPage{Base: s.base(req, lang, ""), Back: workBack(req), Work: *sum, Ranks: [3]int{int(r.GetDay()), int(r.GetWeek()), int(r.GetMonth())},
		Peaks: [3]int{int(t.GetPeaks().GetDay()), int(t.GetPeaks().GetWeek()), int(t.GetPeaks().GetMonth())},
		Peers: ui.PeerCounts{Day: t.GetPeers().GetDay(), Week: t.GetPeers().GetWeek(), Month: t.GetPeers().GetMonth()}, Audio: workAudio(t.GetAudio())}
	if sum.Releases == 0 {
		s.render(w, req, "work", page)
		return
	}
	f := ui.ReleaseFilters{Quality: oneOf(qs.Get("quality"), ui.Qualities),
		MinGB: strings.TrimSpace(qs.Get("min")), MaxGB: strings.TrimSpace(qs.Get("max")), Sort: oneOf(qs.Get("sort"), ui.ReleaseSorts)}
	if f.Sort == "" {
		f.Sort = "peers"
	}
	if sum.Kind == "series" {
		f.Season, f.Episode = number(qs.Get("season")), number(strings.TrimLeft(strings.TrimSpace(qs.Get("episode")), "Ee"))
	}
	o := offset(qs)
	rr := &sniffarrv1.TitleReleasesRequest{Id: id, Quality: key(qualities, f.Quality),
		MinSize: size(f.MinGB), MaxSize: size(f.MaxGB), Sort: key(sorts, f.Sort), Offset: int32(o), Limit: PageSize}
	season, _ := strconv.Atoi(f.Season)
	episode, _ := strconv.Atoi(f.Episode)
	rr.Season, rr.Episode = int32(season), int32(episode)
	res, err := s.cfg.Browse.TitleReleases(req.Context(), connect.NewRequest(rr))
	if err != nil {
		s.fail(w, req, "title releases", err)
		return
	}
	m := res.Msg
	tbl := ui.ReleaseTable{Path: path, Kind: sum.Kind, Filters: f, Total: int(m.GetTotal()), Matched: int(m.GetMatched()), Offset: o, Shown: len(m.GetReleases())}
	for _, n := range m.GetSeasons() {
		tbl.Seasons = append(tbl.Seasons, int(n))
	}
	page.Releases = tbl
	tbl.PrevURL, tbl.NextURL = pager(o, tbl.Shown, m.GetMatched(), page.ReleasePageURL)
	for _, r := range m.GetReleases() {
		tbl.Rows = append(tbl.Rows, ui.Release{InfoHash: hex.EncodeToString(r.GetInfohash()), Name: r.GetName(), Peers: r.GetPeersWeek(), Size: r.GetSize(),
			Quality: qualities[r.GetQuality()], Season: int(r.GetSeason()), Episode: int(r.GetEpisode()),
			FirstSeen: r.GetFirstSeen().AsTime()})
	}
	page.Releases = tbl
	s.render(w, req, "work", page)
}

// torrents serves GET /torrents: the releases under the filters of the
// query, matched to a work or not.
func (s *server) torrents(w http.ResponseWriter, req *http.Request) {
	qs := req.URL.Query()
	lang := s.lang(w, req)
	q := strings.TrimSpace(qs.Get("q"))
	f := ui.Filters{Kind: oneOf(qs.Get("kind"), ui.Kinds), Matched: oneOf(qs.Get("matched"), []string{"yes", "no"}), Quality: oneOf(qs.Get("quality"), ui.Qualities),
		Source: oneOf(qs.Get("source"), ui.Sources), Layer: oneOf(qs.Get("layer"), ui.Layers), MinSizeGB: strings.TrimSpace(qs.Get("min")), Sort: oneOf(qs.Get("sort"), ui.Sorts)}
	if f.Sort == "" {
		f.Sort = "peers"
	}
	f.VoiceLang, f.Voice = s.voice(qs, lang)
	o := offset(qs)
	tr := &sniffarrv1.TorrentsRequest{Query: q, Quality: key(qualities, f.Quality), Source: key(sources, f.Source), Layer: key(kindLayers, f.Layer),
		MinSize: size(f.MinSizeGB), Sort: key(sorts, f.Sort), Offset: int32(o), Limit: PageSize, Lang: lang}
	switch f.Kind {
	case "unknown":
		tr.UnknownKind = true
	case "":
	default:
		tr.Kind = key(kinds, f.Kind)
	}
	if f.Matched != "" {
		tr.Matched = new(f.Matched == "yes")
	}
	tr.Voice, tr.AudioLanguage = apiVoice(f.VoiceLang, f.Voice)
	res, err := s.cfg.Browse.Torrents(req.Context(), connect.NewRequest(tr))
	if err != nil {
		s.fail(w, req, "torrents", err)
		return
	}
	rows, total := res.Msg.GetRows(), res.Msg.GetTotal()
	results := ui.Results{Offset: o, Shown: len(rows), Total: total}
	vdef := ui.DefaultVoiceLang(s.settings().tags, lang)
	results.PrevURL, results.NextURL = pager(o, len(rows), total, func(o int) string {
		return link("/torrents", o, "q", q, "", "kind", f.Kind, "", "matched", f.Matched, "", "quality", f.Quality, "", "vl", f.VoiceLang, vdef,
			"voice", f.Voice, "any", "source", f.Source, "", "layer", f.Layer, "", "min", f.MinSizeGB, "", "sort", f.Sort, "peers")
	})
	for _, x := range rows {
		r := x.GetRelease()
		row := ui.Row{
			InfoHash:  hex.EncodeToString(r.GetInfohash()),
			Name:      r.GetName(),
			Work:      summary(x.GetWork()),
			Peers:     r.GetPeersWeek(),
			Size:      r.GetSize(),
			Kind:      uiOr(kinds, r.GetKind(), "other"),
			Layer:     uiOr(kindLayers, r.GetLayer(), "none"),
			Quality:   qualities[r.GetQuality()],
			Audio:     s.releaseAudio(r.GetAudio()),
			Source:    uiOr(sources, r.GetSource(), "none"),
			FirstSeen: r.GetFirstSeen().AsTime(),
			LastSeen:  r.GetLastSeen().AsTime(),
		}
		if r.GetLayer() == sniffarrv1.Layer_LAYER_CLASSIFIER {
			row.Confidence = new(float64(r.GetKindConfidence()))
		}
		results.Rows = append(results.Rows, row)
	}
	s.render(w, req, "torrents", ui.TorrentsPage{Base: s.base(req, lang, "torrents"), Q: q, Filters: f, Results: results,
		ResetURL: link("/torrents", 0, "q", q, "", "sort", f.Sort, "peers")})
}

// top serves GET /top: the movies or series with the most peers over a
// window. A kind that has no top is movie; all=1 lists every work instead
// of the first topShown.
func (s *server) top(w http.ResponseWriter, req *http.Request) {
	qs := req.URL.Query()
	lang := s.lang(w, req)
	kind := cmp.Or(oneOf(qs.Get("kind"), ui.TopKinds), ui.TopKinds[0])
	win := cmp.Or(oneOf(qs.Get("win"), ui.Windows), "7d")
	vl, mode := s.voice(qs, lang)
	all := qs.Get("all") == "1"
	limit := topShown
	if all {
		limit = topSize
	}
	v, _ := apiVoice(vl, mode)
	res, err := s.cfg.Browse.Top(req.Context(), connect.NewRequest(&sniffarrv1.TopRequest{Kind: key(kinds, kind), Window: key(windows, win), Voice: v,
		VoiceLanguage: vl, Limit: int32(limit), Lang: lang}))
	if err != nil {
		s.fail(w, req, "top", err)
		return
	}
	page := ui.TopPage{Base: s.base(req, lang, "top"), Kind: kind, Window: win, VoiceLang: vl, VoiceMode: mode, Limit: topSize, All: all}
	if at := res.Msg.GetComputedAt(); at != nil {
		page.Computed = at.AsTime()
	}
	if at := res.Msg.GetHistorySince(); at != nil {
		page.Since = at.AsTime()
	}
	for _, e := range res.Msg.GetEntries() {
		wk := ui.Work{WorkSummary: *summary(e.GetWork()), PrevRank: int(e.GetPrevRank()), OnChart: e.GetOnChart().AsDuration(),
			Peak: int(e.GetPeak()), Reentry: e.GetReentry()}
		wk.Rank, wk.Peers = int(e.GetRank()), e.GetPeers()
		if e.Debut != nil {
			wk.Debut = e.GetDebut().AsTime()
		}
		page.Works = append(page.Works, wk)
	}
	s.render(w, req, "top", page)
}

func (s *server) torrent(w http.ResponseWriter, req *http.Request) {
	raw, err := hex.DecodeString(req.PathValue("infohash"))
	if err != nil || len(raw) != infohashLen {
		s.notFound(w, req)
		return
	}
	lang := s.lang(w, req)
	card, err := s.cfg.Browse.Card(req.Context(), connect.NewRequest(&sniffarrv1.CardRequest{Infohash: raw, Lang: lang}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		s.journalOnly(w, req, raw, lang)
		return
	}
	if err != nil {
		s.fail(w, req, "card", err)
		return
	}
	c, r := card.Msg, card.Msg.GetRelease()
	h := hex.EncodeToString(raw)
	t := ui.Torrent{
		InfoHash:      h,
		Name:          r.GetName(),
		Size:          r.GetSize(),
		FileCount:     int(r.GetFileCount()),
		FirstSeen:     r.GetFirstSeen().AsTime(),
		LastSeen:      r.GetLastSeen().AsTime(),
		DiscoveredVia: discoveries[c.GetDiscovery()],
		Kind:          ui.Answer{Value: uiOr(kinds, r.GetKind(), "other"), Layer: uiOr(kindLayers, r.GetLayer(), "none")},
		Source:        ui.Answer{Value: uiOr(sources, r.GetSource(), "none"), Layer: "none"},
		HDR:           r.GetHdr(),
		Codec:         container.CodecFamily(r.GetCodec()),
		Peers:         ui.PeerCounts{Day: c.GetPeers().GetDay(), Week: c.GetPeers().GetWeek(), Month: c.GetPeers().GetMonth()},
		Work:          summary(c.GetWork()),
		TMDB:          tmdbWork(r.GetTmdb()),
		TMDBQuery:     title(r.GetName()),
		RankInWork:    int(c.GetRankInWork()),
	}
	if r.GetLayer() == sniffarrv1.Layer_LAYER_CLASSIFIER {
		t.Kind.Confidence = new(float64(r.GetKindConfidence()))
	}
	switch {
	case r.GetSource() == sniffarrv1.VideoSource_VIDEO_SOURCE_UNSPECIFIED:
	case r.GetClassified():
		t.Source.Layer = "classifier"
		t.Source.Confidence = new(float64(r.GetSourceConfidence()))
	default:
		t.Source.Layer = "rules"
	}
	for _, l := range s.settings().Languages {
		a := ui.Audio{Lang: l.Tag}
		for _, x := range r.GetAudio() {
			if x.GetLanguage() != l.Tag {
				continue
			}
			a = audioOf(x)
			if x.GetScriptHint() && len(l.Scripts) > 0 {
				a.Script = strings.ToLower(l.Scripts[0])
			}
		}
		t.Audio = append(t.Audio, a)
	}
	for _, h := range c.GetRules() {
		t.Rules = append(t.Rules, ui.RuleHit{Rule: h.GetRule(), Match: h.GetMatch()})
	}
	for _, e := range c.GetJournal() {
		t.Journal = append(t.Journal, journalEntry(e))
	}
	t.JournalTotal, t.JournalAll = c.GetJournalTotal(), req.URL.Query().Get("journal") == "all"
	t.JournalOlder = t.JournalTotal - int64(len(t.Journal))
	if before := journalBefore(req); before > 0 {
		j, err := s.journalOf(req.Context(), raw, before)
		if err != nil {
			s.fail(w, req, "journal", err)
			return
		}
		t.Journal, t.JournalTotal, t.JournalOlder = j.Journal, j.JournalTotal, j.JournalOlder
	}
	all := req.URL.Query().Get("files") == "all"
	files := c.GetFiles()
	t.Files = ui.FileList{InfoHash: h, Stored: len(files), All: all}
	if !all && len(files) > cardFiles {
		files = files[:cardFiles]
	}
	for _, f := range files {
		t.Files.Files = append(t.Files.Files, ui.File{Path: f.GetPath(), Size: f.GetSize()})
	}
	s.render(w, req, "torrent", ui.TorrentPage{Base: s.base(req, lang, "torrents"), BackURL: backURL(req), Torrent: t})
}

// journalOnly renders the card of an infohash the store keeps no torrent
// of: its journal, or 404 when it has none.
func (s *server) journalOnly(w http.ResponseWriter, req *http.Request, raw []byte, lang string) {
	t, err := s.journalOf(req.Context(), raw, journalBefore(req))
	if err != nil {
		s.fail(w, req, "journal", err)
		return
	}
	if len(t.Journal) == 0 {
		s.notFound(w, req)
		return
	}
	t.JournalOnly, t.JournalAll = true, req.URL.Query().Get("journal") == "all"
	s.render(w, req, "torrent", ui.TorrentPage{Base: s.base(req, lang, "torrents"), BackURL: backURL(req), Torrent: t})
}

// journal serves GET /t/{infohash}/journal, the page of the infohash's
// journal before the entry of ID before, or the newest without it: to htmx
// asking for "jlist", its every row; for "jpage-<id>", its rows under those
// of the day in day; to any other request, a redirect to the card showing
// them.
func (s *server) journal(w http.ResponseWriter, req *http.Request) {
	raw, err := hex.DecodeString(req.PathValue("infohash"))
	if err != nil || len(raw) != infohashLen {
		s.notFound(w, req)
		return
	}
	before, target := journalBefore(req), req.Header.Get("HX-Target")
	page := strings.HasPrefix(target, "jpage-")
	if req.Header.Get("HX-Request") != "true" || (target != "jlist" && !page) {
		q := url.Values{"journal": {"all"}}
		if before > 0 {
			q.Set("before", strconv.FormatInt(before, 10))
		}
		http.Redirect(w, req, "/t/"+hex.EncodeToString(raw)+"?"+q.Encode()+"#journal", http.StatusSeeOther)
		return
	}
	t, err := s.journalOf(req.Context(), raw, before)
	if err != nil {
		s.fail(w, req, "journal", err)
		return
	}
	t.JournalAll = true
	if day := req.URL.Query().Get("day"); page && validDay(day) {
		t.JournalAfter = day
	}
	s.render(w, req, "torrent", ui.TorrentPage{Base: s.base(req, s.lang(w, req), "torrents"), Torrent: t})
}

// journalBefore is the ID the request's before parameter names, or 0.
func journalBefore(req *http.Request) int64 {
	id, err := strconv.ParseInt(req.URL.Query().Get("before"), 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

// validDay reports whether s is a day as "2006-01-02".
func validDay(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

// journalOf is the torrent of the infohash as a page of its journal alone
// tells it: its newest ui.JournalPageSize entries before the entry of ID
// before, or of all for 0.
func (s *server) journalOf(ctx context.Context, raw []byte, before int64) (ui.Torrent, error) {
	res, err := s.cfg.Browse.Journal(ctx, connect.NewRequest(&sniffarrv1.JournalRequest{Infohash: raw, Before: before, Limit: ui.JournalPageSize}))
	if err != nil {
		return ui.Torrent{}, err
	}
	t := ui.Torrent{InfoHash: hex.EncodeToString(raw), JournalTotal: res.Msg.GetTotal(), JournalOlder: res.Msg.GetOlder()}
	for _, e := range res.Msg.GetEntries() {
		t.Journal = append(t.Journal, journalEntry(e))
	}
	return t, nil
}

// journalEntry is the UI's view of an entry, its detail decoded; a detail
// that is not a JSON object is kept whole under "detail".
func journalEntry(e *sniffarrv1.JournalEntry) ui.JournalEntry {
	out := ui.JournalEntry{ID: e.GetId(), At: e.GetAt().AsTime(), Kind: e.GetKind(), Outcome: e.GetOutcome()}
	if d := e.GetDetail(); d != "" {
		if err := json.Unmarshal([]byte(d), &out.Detail); err != nil {
			out.Detail = map[string]any{"detail": d}
		}
	}
	return out
}

// title is the release's title key without its prefix, or "": what the
// card's TMDB and IMDb searches look for while the title is unmatched.
func title(name string) string {
	k := names.Parse(name).Key
	if _, t, ok := strings.Cut(k, ":"); ok {
		return t
	}
	return k
}

// workBack is the page a title's page leads back to: the one the from
// parameter of the UI's own links names, else the one the request came from,
// else "".
func workBack(req *http.Request) string {
	if b := ui.BackTarget(req.URL.Query().Get("from")); b != "" {
		return b
	}
	if u := ownReferer(req); u != nil {
		return ui.BackTarget(u.RequestURI())
	}
	return ""
}

// ownReferer is the Referer of a request made from a page of this host, or nil.
func ownReferer(req *http.Request) *url.URL {
	u, err := url.Parse(req.Referer())
	if err != nil || (u.Host != "" && u.Host != req.Host) {
		return nil
	}
	return u
}

// backURL is the page of the UI's own the request came from, or "": the
// torrents, a movie's or series' page, or the top.
func backURL(req *http.Request) string {
	u := ownReferer(req)
	if u == nil {
		return ""
	}
	if u.Path == "/torrents" || u.Path == "/top" || strings.HasPrefix(u.Path, "/movie/") || strings.HasPrefix(u.Path, "/tv/") {
		return u.RequestURI()
	}
	return ""
}

// statHours is how many clock hours of new torrents the data page asks for:
// 26 calendar weeks, the current one included, and a day to spare.
const statHours = (26*7 + 1) * 24

func (s *server) data(w http.ResponseWriter, req *http.Request) {
	now := s.cfg.Now()
	res, err := s.cfg.Browse.Stats(req.Context(), connect.NewRequest(&sniffarrv1.StatsRequest{Hours: statHours}))
	if err != nil {
		s.fail(w, req, "stats", err)
		return
	}
	st := res.Msg
	computed := now
	if at := st.GetComputedAt(); at != nil {
		computed = at.AsTime()
	}
	hours := st.GetHours()
	if len(hours) < statHours {
		hours = append(hours, make([]int64, statHours-len(hours))...)
	}
	b := s.base(req, s.lang(w, req), "data")
	hourly, daily, weekly := charts(b, computed, hours)
	out := ui.Stats{
		Computed:   computed,
		Interval:   st.GetCountsInterval().AsDuration(),
		Total:      st.GetTotal(),
		NewDay:     sumLast(daily, 1),
		NewWeek:    sumLast(daily, 7),
		New24h:     sumLast(hourly, 24),
		Classifier: ui.ClassifierStats{Pending: st.GetPending(), DoneDay: st.GetTokensUsedDay(), LimitDay: st.GetTokensLimitDay(), PaceDay: dayPace(now, st.GetTokensUsedDay())},
		Probe:      ui.ProbeStats{RxDay: st.GetProbeBytesRxDay(), TxDay: st.GetProbeBytesTxDay(), LimitDay: st.GetProbeBytesLimitDay(), PaceDay: dayPace(now, st.GetProbeBytesRxDay())},
		Hourly:     hourly, Daily: daily, Weekly: weekly,
	}
	c := s.settings()
	out.Queue = taskQueues(st, c.Probes)
	byKind := map[string]int64{}
	for _, c := range st.GetKinds() {
		byKind[uiOr(kinds, c.GetKind(), "")] += c.GetCount()
	}
	for _, k := range ui.Kinds {
		out.ByKind = append(out.ByKind, ui.Count{Key: k, N: byKind[k]})
	}
	byLayer := map[string]int64{}
	for _, c := range st.GetLayers() {
		byLayer[uiOr(kindLayers, c.GetLayer(), "none")] += c.GetCount()
	}
	for _, k := range ui.Layers {
		out.ByLayer = append(out.ByLayer, ui.Count{Key: k, N: byLayer[k]})
	}
	bySource := map[string]int64{}
	for _, c := range st.GetSources() {
		bySource[uiOr(sources, c.GetSource(), "none")] += c.GetCount()
	}
	for _, k := range ui.Sources {
		out.BySource = append(out.BySource, ui.Count{Key: k, N: bySource[k]})
	}
	audio := map[string]*sniffarrv1.AudioCounts{}
	for _, a := range st.GetAudio() {
		audio[a.GetLanguage()] = a
	}
	for _, tag := range c.tags {
		a := audio[tag]
		out.Voice = append(out.Voice, ui.VoiceStats{Lang: tag, Bands: [4]int64{a.GetMarker(), a.GetLikely(), a.GetUnlikely(), st.GetTotal() - a.GetMarker() - a.GetLikely() - a.GetUnlikely()}})
	}
	for _, c := range st.GetRejected() {
		k, ok := drops[c.GetReason()]
		if !ok {
			continue
		}
		out.Dropped = append(out.Dropped, ui.Count{Key: k, N: c.GetCount()})
		out.DroppedTotal += c.GetCount()
	}
	slices.SortStableFunc(out.Dropped, func(a, b ui.Count) int {
		return cmp.Or(cmp.Compare(b.N, a.N), cmp.Compare(slices.Index(ui.DropReasons, a.Key), slices.Index(ui.DropReasons, b.Key)))
	})
	s.render(w, req, "data", ui.DataPage{Base: b, Stats: out, Features: s.features(req.Context())})
}

// features are the API's optional features as Settings tells them now, in
// ui.FeatureKeys order; none when it fails, which is logged.
func (s *server) features(ctx context.Context) []ui.Feature {
	res, err := s.cfg.Browse.Settings(ctx, connect.NewRequest(&sniffarrv1.SettingsRequest{}))
	if err != nil {
		s.cfg.Log.WarnContext(ctx, "settings", "err", err)
		return nil
	}
	byKey := map[string]ui.Feature{}
	for _, f := range res.Msg.GetFeatures() {
		if k, ok := featureKeys[f.GetFeature()]; ok {
			byKey[k] = ui.Feature{Key: k, On: f.GetOn(), Works: f.GetWorks(), Setting: f.GetSetting(), Values: f.GetValues()}
		}
	}
	out := make([]ui.Feature, 0, len(byKey))
	for _, k := range ui.FeatureKeys {
		if f, ok := byKey[k]; ok {
			out = append(out, f)
		}
	}
	return out
}

// noProbers reports whether Settings tells probes on and no prober
// connected; false when it fails.
func (s *server) noProbers(ctx context.Context) bool {
	for _, f := range s.features(ctx) {
		if f.Key == "probes" {
			return f.On && !f.Works
		}
	}
	return false
}

// charts folds counts per clock hour, the latest first, into bars for the
// last 48 hours, the last 30 calendar days and the last 26 calendar weeks,
// Monday first, in b's zone, labelled by b.Time and b.Date; the last bar of
// each is the current, unfinished period, outlined up to its projection.
func charts(b ui.Base, now time.Time, hours []int64) (hourly, daily, weekly ui.Chart) {
	const nh, nd, nw = 48, 30, 26
	loc := b.Loc
	first := now.Truncate(time.Hour)
	today := dayStart(now.In(loc))
	week := today.AddDate(0, 0, -mondayOffset(today))
	rolling := func(period time.Duration) float64 {
		var sum float64
		lo := now.Add(-period)
		for i, n := range hours {
			start := first.Add(-time.Duration(i) * time.Hour)
			end := start.Add(time.Hour)
			if end.After(now) {
				end = now
			}
			if !end.After(lo) {
				break
			}
			from := start
			if from.Before(lo) {
				from = lo
			}
			if span := end.Sub(start); span > 0 {
				sum += float64(n) * float64(end.Sub(from)) / float64(span)
			}
		}
		return sum
	}
	pace := func(v int64, start, end time.Time) int64 {
		period := end.Sub(start)
		return int64(math.Round(projection(rolling(period), v, float64(now.Sub(start))/float64(period))))
	}
	dv, wv := dayWeekTotals(hours, first, today, week, loc, nd, nw)
	var hv []int64
	var hl []string
	for i := min(nh, len(hours)) - 1; i >= 0; i-- {
		hv = append(hv, hours[i])
		hl = append(hl, b.Time(first.Add(-time.Duration(i)*time.Hour)))
	}
	dl, wl := dayLabels(b, today, nd, 1), dayLabels(b, week, nw, 7)
	return ui.NewBarChart(hv, hl, 12, true, pace(hv[len(hv)-1], first, first.Add(time.Hour))),
		ui.NewBarChart(dv, dl, 7, true, pace(dv[nd-1], today, today.AddDate(0, 0, 1))),
		ui.NewBarChart(wv, wl, 4, true, pace(wv[nw-1], week, week.AddDate(0, 0, 7)))
}

// projection is what an unfinished period comes to: the count over the
// same length of time ending now, rolling, weighed against the period's own
// pace, v by the share done, whose weight periodWeight gives.
func projection(rolling float64, v int64, done float64) float64 {
	w := periodWeight(done)
	if w == 0 {
		return rolling
	}
	return (1-w)*rolling + w*float64(v)/done
}

// periodWeight is the weight of a period's own pace once the share done of
// it has passed: 0 at its start, 3/4 halfway, 1 at its end, rising as
// 1-9^-done scaled to reach 1. It falls to 0 as fast as done, so the pace
// over a sliver of the period stays bounded.
func periodWeight(done float64) float64 {
	done = min(max(done, 0), 1)
	return (1 - math.Pow(9, -done)) * 9 / 8
}

// dayWeekTotals sums counts per clock hour, the latest at first, into the nd
// calendar days ending today and the nw weeks ending with the one starting
// on week, in loc, the oldest first.
func dayWeekTotals(hours []int64, first, today, week time.Time, loc *time.Location, nd, nw int) (dv, wv []int64) {
	dv, wv = make([]int64, nd), make([]int64, nw)
	for i, n := range hours {
		day := dayStart(first.Add(-time.Duration(i) * time.Hour).In(loc))
		if d := calendarDays(day, today); d < nd {
			dv[nd-1-d] += n
		}
		if w := calendarDays(day.AddDate(0, 0, -mondayOffset(day)), week) / 7; w < nw {
			wv[nw-1-w] += n
		}
	}
	return dv, wv
}

// dayLabels names n periods of step days by b.Date, the last starting on last.
func dayLabels(b ui.Base, last time.Time, n, step int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = b.Date(last.AddDate(0, 0, step*(i-n+1)))
	}
	return out
}

// taskQueues returns the queue of st per ui.TaskKinds, that of probes only
// with probes, or none when st has no queue.
func taskQueues(st *sniffarrv1.StatsResponse, probes bool) []ui.TaskQueue {
	if st.GetQueueFetches() == nil && st.GetQueueLookups() == nil && st.GetQueueProbes() == nil {
		return nil
	}
	queues := []*sniffarrv1.TaskQueue{st.GetQueueFetches(), st.GetQueueLookups()}
	if probes {
		queues = append(queues, st.GetQueueProbes())
	}
	var out []ui.TaskQueue
	for i, q := range queues {
		tq := ui.TaskQueue{Kind: ui.TaskKinds[i], Paced: q.GetPerMinute() > 0}
		for _, l := range q.GetLevels() {
			tq.Levels = append(tq.Levels, ui.QueueLevel{Priority: int(l.GetPriority()), Tasks: l.GetTasks(), ETA: l.GetEta().AsDuration(), Known: l.GetEta() != nil})
		}
		out = append(out, tq)
	}
	return out
}

// dayPace is what v, spent so far on the UTC day of now, comes to by its end
// at the same pace; 0 until a tenth of the day has passed.
func dayPace(now time.Time, v int64) int64 {
	done := float64(now.Sub(dayStart(now.UTC()))) / float64(24*time.Hour)
	if done < 0.1 {
		return 0
	}
	return int64(math.Round(float64(v) / done))
}

// dayStart is midnight of t's day in its zone.
func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// mondayOffset is how many days t's day is past the Monday of its week.
func mondayOffset(t time.Time) int {
	return (int(t.Weekday()) + 6) % 7
}

// calendarDays counts the days from day start a to day start b in one zone;
// a clock change between them is an hour, not a day.
func calendarDays(a, b time.Time) int {
	return int(math.Round(b.Sub(a).Hours() / 24))
}

// sumLast sums the values of the chart's last n bars.
func sumLast(c ui.Chart, n int) int64 {
	var sum int64
	for _, b := range c.Bars[max(0, len(c.Bars)-n):] {
		sum += b.Value
	}
	return sum
}

// requestTorrent serves POST /t/{infohash}/peers and /probe for the release.
func (s *server) requestTorrent(w http.ResponseWriter, req *http.Request) {
	raw, err := hex.DecodeString(req.PathValue("infohash"))
	if err != nil || len(raw) != infohashLen {
		http.NotFound(w, req)
		return
	}
	s.request(w, req, "torrent", "/t/"+hex.EncodeToString(raw), &sniffarrv1.Releases{Of: &sniffarrv1.Releases_Infohash{Infohash: raw}})
}

// requestWork serves POST /movie/{id}/peers and /probe, and the same under
// /tv, for every release of the title.
func (s *server) requestWork(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		tmdbID, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
		if err != nil || tmdbID <= 0 {
			http.NotFound(w, req)
			return
		}
		s.request(w, req, "work", ui.WorkPath(kind, tmdbID), &sniffarrv1.Releases{Of: &sniffarrv1.Releases_Work{Work: ui.WorkID(kind, tmdbID)}})
	}
}

// request asks the API for the action of the path, peers, probe or match,
// of the releases r names on the page of the card at path. It answers an
// htmx request for an "act-" target with the fragment "act", and sends any
// other back to the card.
func (s *server) request(w http.ResponseWriter, req *http.Request, page, path string, r *sniffarrv1.Releases) {
	action, lang := req.PathValue("action"), s.lang(w, req)
	var ans ui.Requested
	var err error
	switch action {
	case "peers":
		var res *connect.Response[sniffarrv1.RefreshPeersResponse]
		if res, err = s.cfg.Browse.RefreshPeers(req.Context(), connect.NewRequest(&sniffarrv1.RefreshPeersRequest{Releases: r})); err == nil {
			ans.Releases = int(res.Msg.GetReleases())
		}
	case "probe":
		if !s.settings().Probes {
			http.NotFound(w, req)
			return
		}
		var res *connect.Response[sniffarrv1.RequestProbeResponse]
		if res, err = s.cfg.Browse.RequestProbe(req.Context(), connect.NewRequest(&sniffarrv1.RequestProbeRequest{Releases: r})); err == nil {
			ans.Releases = int(res.Msg.GetReleases())
			ans.NoProbers = ans.Releases > 0 && s.noProbers(req.Context())
		}
	case "match":
		ans, err = s.requestMatch(req.Context(), r, lang)
	default:
		http.NotFound(w, req)
		return
	}
	if c := connect.CodeOf(err); c == connect.CodeNotFound || c == connect.CodeInvalidArgument {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		s.fail(w, req, "request "+action, err)
		return
	}
	if req.Header.Get("HX-Request") != "true" || !strings.HasPrefix(req.Header.Get("HX-Target"), "act-") {
		http.Redirect(w, req, path, http.StatusSeeOther)
		return
	}
	ans.Base, ans.Action = s.base(req, lang, ""), action
	s.render(w, req, page, ans)
}

// matchFailures name the RequestMatch errors the card's answer explains.
var matchFailures = map[connect.Code]string{connect.CodeResourceExhausted: "budget", connect.CodeFailedPrecondition: "off", connect.CodeUnavailable: "unavailable"}

// requestMatch asks RequestMatch to look the titles of r up and answers
// with what it found, or with why it could not look; any other error is
// returned.
func (s *server) requestMatch(ctx context.Context, r *sniffarrv1.Releases, lang string) (ui.Requested, error) {
	res, err := s.cfg.Browse.RequestMatch(ctx, connect.NewRequest(&sniffarrv1.RequestMatchRequest{Releases: r, Lang: lang}))
	if f, ok := matchFailures[connect.CodeOf(err)]; ok && err != nil {
		return ui.Requested{Failure: f}, nil
	}
	if err != nil {
		return ui.Requested{}, err
	}
	ans := ui.Requested{Titles: int(res.Msg.GetTitles())}
	if ws := res.Msg.GetWorks(); len(ws) > 0 {
		ans.Work = summary(ws[0])
	}
	return ans, nil
}
