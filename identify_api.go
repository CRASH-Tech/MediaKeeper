package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// What the web interface shares between "a download needs you" and "fix a
// title of the library": searching the sources for a unit and applying the
// administrator's choice.

// candidate is a search result offered to the administrator.
type candidate struct {
	Source        string `json:"source"`
	SourceName    string `json:"sourceName"`
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Title         string `json:"title"`
	OriginalTitle string `json:"originalTitle,omitempty"`
	Year          int    `json:"year,omitempty"`
}

// resolveRequest is the administrator's decision about a unit.
type resolveRequest struct {
	Key     string `json:"key"`    // downloads: which unit of the download
	Source  string `json:"source"` // a candidate from the search ...
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`     // ... or an IMDb number, tmdb:ID, a link
	AsMovie bool   `json:"asMovie"` // a series kept as one file
	Season  int    `json:"season"`  // for a file without an episode number
	Episode int    `json:"episode"`
	Only    bool   `json:"only"` // of a movie's versions, this file alone: it is another movie
}

var errNeedEpisode = errors.New("this is a series: give the season and the episode of the file, or keep it as a movie")

// candidatesFor looks a unit up in all sources: by the text the
// administrator typed, or by the unit's own title.
func candidatesFor(a *App, u *Unit, query string) []candidate {
	var found []Found
	if query = strings.TrimSpace(query); query != "" {
		// "Форсаж 2026": the year is a hint, not a part of the title.
		title, year := cleanTitle(query)
		if title == "" {
			title = query
		}
		found = a.search(u.Kind, title, year)
	} else {
		found = a.search(u.Kind, u.Title, u.Year)
		for _, alt := range u.Alt {
			found = mergeFound(found, a.search(u.Kind, alt, u.Year))
		}
		if cyr := toCyrillic(u.Title); cyr != "" {
			found = mergeFound(found, a.search(u.Kind, cyr, u.Year))
		}
	}
	list := []candidate{}
	for _, f := range found {
		for i, r := range f.Results {
			if i == 6 {
				break
			}
			list = append(list, candidate{r.Source, f.Provider.Name(), r.ID, r.Kind, r.Title, r.OriginalTitle, r.Year})
		}
	}
	return list
}

// matchFor loads the chosen catalogue entry and settles the cases the
// console dialog asks about: a series picked for a file without an episode
// number, a movie picked for what looked like an episode.
func matchFor(a *App, u *Unit, req resolveRequest) (*Match, error) {
	var m *Match
	var err error
	if req.Ref != "" {
		ref, ok := parseRef(strings.TrimSpace(req.Ref))
		if !ok {
			return nil, errors.New("not an IMDb number, tmdb:ID, kp:ID, tvmaze:ID or a link to one of the catalogues")
		}
		m, err = a.lookupRef(ref, u.Kind)
	} else {
		m, err = a.hub.Load(SearchResult{Source: req.Source, Kind: req.Kind, ID: req.ID})
	}
	if err != nil {
		return nil, err
	}
	switch {
	case m.Show != nil && u.Kind == kindMovie && req.AsMovie:
		m = &Match{Movie: m.Show.AsMovie()}
	case m.Show != nil && u.Kind == kindMovie:
		if req.Episode < 1 {
			return nil, errNeedEpisode
		}
		u.asEpisode(req.Season, req.Episode)
	case m.Movie != nil && u.Kind == kindTV:
		if !u.asMovie() {
			return nil, fmt.Errorf("%q is a movie, but there are %d files", m.Movie.Title, len(u.Files))
		}
	}
	return m, nil
}

// firstFailure finds what went wrong in the organizer's output.
func firstFailure(out string) error {
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "✗") {
			return errors.New(strings.TrimSpace(strings.TrimPrefix(line, "✗")))
		}
	}
	return nil
}

// fixUnit prepares re-identifying a title of the library: an organizer over
// the library folder the title is in, the unit made of the title's files,
// and the files MediaKeeper generated for the current, wrong identity. A
// movie comes with its versions next to it, unless only is set.
func (s *Server) fixUnit(id string, only bool, out *bytes.Buffer) (a *App, u *Unit, generated []string, err error) {
	cat, err := s.lib.Catalog()
	if err != nil {
		return nil, nil, nil, err
	}
	providers, _, err := buildProviders(s.config())
	if err != nil {
		return nil, nil, nil, err
	}
	var anyFile string
	if it := cat.items[id]; it != nil {
		anyFile = it.Path
	} else if show := cat.shows[id]; show != nil && len(show.Episodes()) > 0 {
		anyFile = show.Episodes()[0].Path
	} else {
		return nil, nil, nil, errNotFound
	}
	r := s.rootFor(anyFile)
	ui := NewUI(strings.NewReader(""), out)
	a = &App{ui: ui, root: r.Path, kind: r.Kind, out: r.Path, yes: true, refresh: true, noTags: s.tagsOff()}
	a.hub = NewHub(providers, func(name, reason string) { ui.Printf("(source %s is off: %s)\n", name, reason) })
	if a.files, err = scanRoot(r); err != nil {
		return nil, nil, nil, err
	}
	byPath := map[string]*MediaFile{}
	for _, f := range a.files {
		byPath[f.Path] = f
	}
	sidecar := func(it *CatItem, suffix string) string {
		return strings.TrimSuffix(it.Path, filepath.Ext(it.Path)) + suffix
	}

	var items []*CatItem
	show := cat.shows[id]
	if it := cat.items[id]; it != nil && it.Kind == kindEpisode {
		show = it.Show // an episode stands for its series
	} else if it != nil {
		if items = it.nextTo(); only {
			items = []*CatItem{it}
		}
		u = &Unit{Kind: kindMovie, Title: it.Title, Year: it.Year}
		for _, v := range items {
			generated = append(generated, sidecar(v, ".nfo"))
		}
	}
	if show != nil {
		items = show.Files()
		u = &Unit{Kind: kindTV, Title: show.Title, Year: show.Year}
		for _, ep := range items {
			generated = append(generated, sidecar(ep, ".nfo"), sidecar(ep, "-thumb.jpg"))
		}
		if show.Dir != "" {
			generated = append(generated, filepath.Join(show.Dir, "tvshow.nfo"))
			seasonPosters, _ := filepath.Glob(filepath.Join(show.Dir, "season*-poster.jpg"))
			generated = append(generated, seasonPosters...)
		}
	}
	if u == nil {
		return nil, nil, nil, errNotFound
	}
	for _, it := range items {
		f := byPath[it.Path]
		if f == nil {
			return nil, nil, nil, errors.New("the files have changed, reload the page")
		}
		// The number of an episode may be known only from its .nfo.
		if g := &f.Guess; it.Kind == kindEpisode && it.Episode > 0 &&
			(len(g.Episodes) == 0 || g.Season != it.Season.Number || g.Episodes[0] != it.Episode) {
			g.IsSeries, g.Season, g.Episodes = true, it.Season.Number, episodeRange(it.Episode, it.EpisodeEnd)
		}
		u.Files = append(u.Files, f)
	}
	// Artwork belongs to the title only if the folder does.
	if _, own := a.library(u.Files); own != "" {
		generated = append(generated, filepath.Join(own, "poster.jpg"), filepath.Join(own, "backdrop.jpg"))
	}
	return a, u, generated, nil
}

// fixOptions adjust a re-identification made from the edit form.
type fixOptions struct {
	keepArt bool         // the artwork stays as it is
	edit    func(*Match) // hand-made changes to the catalogue's description
}

// fix re-identifies a title of the library as something else: its files are
// renamed and moved as for a new title, and its .nfo and artwork replaced.
// The run is journaled, so "mediakeeper -undo" puts the names back. It
// returns where the title is now: the series folder, or the movie's file.
//
// Versions of a movie in other folders are the same title: they follow, each
// folder on its own.
func (s *Server) fix(id string, req resolveRequest, opt fixOptions) (string, error) {
	var others []*CatItem
	if cat, err := s.lib.Catalog(); err == nil && !req.Only {
		if it := cat.items[id]; it != nil && it.Kind == kindMovie {
			others = it.elsewhere()
		}
	}
	dst, err := s.fixOne(id, req, opt)
	for _, v := range others {
		if err == nil {
			_, err = s.fixOne(v.ID, req, opt)
		}
	}
	return dst, err
}

func (s *Server) fixOne(id string, req resolveRequest, opt fixOptions) (string, error) {
	s.organizing.Lock()
	defer s.organizing.Unlock()

	var out bytes.Buffer
	a, u, generated, err := s.fixUnit(id, req.Only, &out)
	if err != nil {
		return "", err
	}
	if fileTags.writing(u.Files...) {
		return "", errTagsBeingWritten
	}
	m, err := matchFor(a, u, req)
	if err != nil {
		return "", err
	}
	a.localize(m)
	if opt.edit != nil {
		opt.edit(m)
	}
	plan := &Plan{}
	dst := ""
	if m.Show != nil {
		dst, _ = a.showPlace(u.Files, m.Show)
		if err := a.AddShow(plan, u, m.Show); err != nil {
			return "", err
		}
	} else {
		a.AddMovie(plan, u.Files, m.Movie)
	}
	// Nothing is touched if the new name is taken by another title.
	for _, it := range plan.Items {
		switch {
		case it.Conflict != "":
			return "", errors.New(it.Conflict)
		case it.IsDir || it.Move.Src == "" || it.From == it.Move.Dst:
		case exists(it.Move.Dst):
			return "", fmt.Errorf("%s is already in the library", a.rel(a.root, it.Move.Dst))
		}
		if dst == "" && !it.IsDir && it.Move.Dst != "" {
			dst = it.Move.Dst
		}
	}
	before, _ := s.lib.Catalog()
	for _, path := range generated {
		if opt.keepArt && strings.HasSuffix(path, ".jpg") && !strings.HasSuffix(path, "-thumb.jpg") {
			continue
		}
		os.Remove(path)
	}
	a.Apply(plan)
	s.refresh()
	moves := map[string]string{}
	for _, it := range plan.Items {
		if it.Move.Src != "" && !it.IsDir && exists(it.Move.Dst) {
			moves[it.From] = it.Move.Dst
		}
	}
	s.moved(before, moves)
	if err := firstFailure(out.String()); err != nil {
		return "", err
	}
	title := ""
	if m.Show != nil {
		title = withYear(m.Show.Title, m.Show.Year)
	} else {
		title = withYear(m.Movie.Title, m.Movie.Year)
	}
	s.log("%q is now %s", u.Title, title)
	return dst, nil
}

// fixAPI serves /api/fix/{id} for administrators.
func (s *Server) fixAPI(w http.ResponseWriter, r *http.Request, id, action string) {
	var err error
	switch {
	case action == "search" && r.Method == http.MethodGet:
		var out bytes.Buffer
		a, u, _, ferr := s.fixUnit(id, false, &out)
		if err = ferr; err == nil {
			writeJSON(w, http.StatusOK, candidatesFor(a, u, r.URL.Query().Get("q")))
			return
		}
	case action == "" && r.Method == http.MethodPost:
		var req resolveRequest
		if err = readJSON(r, &req); err == nil {
			if _, err = s.fix(id, req, fixOptions{}); err == nil {
				writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
				return
			}
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	status := http.StatusBadRequest
	if err == errNotFound {
		status = http.StatusNotFound
	}
	apiError(w, status, err)
}
