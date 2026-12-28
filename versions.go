package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Versions: several files of one movie or one episode — 1080p next to 4K, a
// director's cut. On disk they lie in one folder and differ in a label after
// the title, the way Jellyfin names them:
//
//	Movies/Iron Man (2008)/Iron Man (2008).mkv
//	Movies/Iron Man (2008)/Iron Man (2008) - 2160p HDR.mkv
//
// In the catalogue they are one title: the main version is listed, the
// others are reached through it, and what a user did with one of them (watch
// state, rating) holds for all.

// The words of a release name worth keeping in a label, in the order they
// are put there. Of the sources (the last group) only the first counts.
var (
	versionEditions = []labelWord{
		{"Director's Cut", regexp.MustCompile(`(?i)director'?s[ .-]*cut|режисс[её]рская[ .-]*версия`)},
		{"Extended", regexp.MustCompile(`(?i)\bextended\b|расширенная`)},
		{"Theatrical", regexp.MustCompile(`(?i)\btheatrical\b|театральная`)},
		{"Unrated", regexp.MustCompile(`(?i)\bunrated\b`)},
		{"Remastered", regexp.MustCompile(`(?i)\bremastered\b`)},
		{"IMAX", regexp.MustCompile(`(?i)\bimax\b`)},
	}
	versionPictures = []labelWord{
		{"2160p", regexp.MustCompile(`(?i)\b(?:2160p|4k|uhd)\b`)},
		{"1080p", regexp.MustCompile(`(?i)\b1080[pi]\b`)},
		{"720p", regexp.MustCompile(`(?i)\b720p\b`)},
		{"576p", regexp.MustCompile(`(?i)\b576[pi]\b`)},
		{"480p", regexp.MustCompile(`(?i)\b480[pi]\b`)},
	}
	versionColours = []labelWord{
		{"DV", regexp.MustCompile(`(?i)\b(?:dolby[ .-]*vision|dovi|dv)\b`)},
		{"HDR", regexp.MustCompile(`(?i)\bhdr(?:10)?\b`)},
	}
	versionSources = []labelWord{
		{"Remux", regexp.MustCompile(`(?i)\b(?:bd)?remux\b`)},
		{"BluRay", regexp.MustCompile(`(?i)\b(?:blu-?ray|bdrip|brrip)\b`)},
		{"WEBRip", regexp.MustCompile(`(?i)\b(?:web-?rip|web-?dl-?rip)\b`)},
		{"WEB-DL", regexp.MustCompile(`(?i)\bweb-?dl\b`)},
		{"HDTV", regexp.MustCompile(`(?i)\bhdtv(?:rip)?\b`)},
		{"DVD", regexp.MustCompile(`(?i)\bdvd(?:rip|\d)?\b`)},
	}

	reVersionNo  = regexp.MustCompile(`(?i)^version \d+$`)
	reNamedYear  = regexp.MustCompile(`\(\d{4}\)$`)
	rePart       = regexp.MustCompile(`(?i)(?:^|[ ._(\[-])(?:cd|disc|disk|part|pt|часть)[ ._-]*(\d{1,2})(?:$|[ ._)\]-])`)
	reNoVersion  = regexp.MustCompile(`(?i)(?:^|[ ._(\[-])(?:sample|trailer|трейлер|featurette)(?:$|[ ._)\]-])`)
	reResolution = regexp.MustCompile(`\d{3,4}p`)
)

type labelWord struct {
	label string
	re    *regexp.Regexp
}

func stemOf(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// releaseLabel is what a file name says about the version: "IMAX 2160p HDR
// Remux", "" if nothing. Only what follows the year or the episode number is
// read: before it the words belong to the title.
func releaseLabel(stem string) string {
	s := afterTitle(stem)
	var out []string
	take := func(words []labelWord, most int) {
		for _, w := range words {
			if most > 0 && w.re.MatchString(s) {
				out = append(out, w.label)
				most--
			}
		}
	}
	take(versionEditions, len(versionEditions))
	take(versionPictures, 1)
	take(versionColours, len(versionColours))
	take(versionSources, 1)
	return strings.Join(out, " ")
}

// afterTitle is the part of a file name behind the year or the episode
// number, or all of it if there is neither.
func afterTitle(stem string) string {
	s := asWords(stem)
	if m := reSxE.FindStringIndex(s); m != nil {
		return s[m[1]:]
	}
	if all := reYear.FindAllStringIndex(s, -1); len(all) > 0 && all[len(all)-1][0] > 0 {
		return s[all[len(all)-1][1]:]
	}
	return s
}

// partOf is the number of the part, for a film cut in two ("cd1"): parts are
// no versions of each other.
func partOf(stem string) string {
	if m := rePart.FindStringSubmatch(afterTitle(stem)); m != nil {
		return strings.TrimLeft(m[1], "0")
	}
	return ""
}

// givenLabel is the label a file already has after its title ("… - 2160p"):
// ok tells whether stem is title with a label. Anything is a label after a
// title with its year; otherwise it has to look like one ("Alien - Covenant"
// is no version of "Alien").
func givenLabel(stem, title string) (label string, ok bool) {
	rest, ok := strings.CutPrefix(stem, title+" - ")
	if !ok {
		if rest, ok = strings.CutPrefix(stem, title+" ["); !ok || !strings.HasSuffix(rest, "]") {
			return "", false
		}
		rest = strings.TrimSuffix(rest, "]")
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || !reNamedYear.MatchString(title) && !reVersionNo.MatchString(rest) && releaseLabel(rest) == "" {
		return "", false
	}
	return rest, true
}

// heightLabel names a picture size the way releases do; wide films are cut
// in height, so the width counts as well.
func heightLabel(width, height int) string {
	switch {
	case height <= 0:
		return ""
	case width >= 3000 || height >= 1600:
		return "2160p"
	case width >= 1700 || height >= 900:
		return "1080p"
	case width >= 1100 || height >= 650:
		return "720p"
	case height > 500:
		return "576p"
	}
	return "480p"
}

// --------------------------------------------------------------- filing

// versionStems chooses the file names (without the extension) for files of one
// title that go to dir as name. A title of one file has the plain name; with
// several, each gets a label if its name tells of one, and a taken name
// always does. files are as they lie before the run. conflicts[i] tells why a
// file cannot be filed: it is in the library already, or is no version of the
// title at all.
func (p *Plan) versionStems(files []*MediaFile, dir, name string) (stems, conflicts []string) {
	stems, conflicts = make([]string, len(files)), make([]string, len(files))
	if p.stems == nil {
		p.stems = map[string]string{}
	}
	place := func(stem string) string { return strings.ToLower(filepath.Join(dir, stem)) }
	// The videos of dir by their names, as they are found now.
	taken := map[string]string{}
	for _, e := range readDir(dir) {
		if videoExts[strings.ToLower(filepath.Ext(e.Name()))] {
			taken[place(stemOf(e.Name()))] = filepath.Join(dir, e.Name())
		}
	}
	for key, path := range p.stems {
		if filepath.Dir(key) == strings.ToLower(dir) {
			taken[key] = path
		}
	}
	mine := map[string]bool{}
	for _, f := range files {
		mine[f.Path] = true
	}
	crowded := len(files) > 1
	var copies []string // the versions already there
	for key, path := range taken {
		plain := place(name)
		if mine[path] || key != plain && !strings.HasPrefix(key, plain+" - ") {
			continue
		}
		crowded = true
		copies = append(copies, path)
	}

	for i, f := range files {
		orig := f.Path
		cur, folder := stemOf(orig), filepath.Base(filepath.Dir(orig))
		found := releaseLabel(cur)
		label, given := "", false
		if reNamedYear.MatchString(folder) {
			label, given = givenLabel(cur, folder)
		}
		if !given {
			label, given = givenLabel(cur, name)
		}
		if !given && crowded {
			label = found
		}
		stem := name
		if label = sanitize(label); label != "" {
			stem += " - " + label
		}
		free := func(stem string) bool {
			other := taken[place(stem)]
			return other == "" || other == orig
		}
		copied := slices.IndexFunc(copies, func(path string) bool {
			return filepath.Dir(path) != filepath.Dir(orig) && sameVideo(path, orig)
		})
		switch {
		case copied >= 0:
			conflicts[i] = filepath.Base(copies[copied]) + " is already in the library, and it is the same video"
		case free(stem):
		case reNoVersion.MatchString(cur), partOf(cur) != partOf(name) && partOf(cur) != "":
			conflicts[i] = "the same name is already taken by " + filepath.Base(taken[place(stem)])
		default:
			base := firstNonEmpty(found, pictureLabel(orig))
			n := 2
			if base == "" {
				base = "Version"
			} else if stem = name + " - " + base; free(stem) {
				n = 0
			}
			for ; n > 0; n++ {
				if stem = fmt.Sprintf("%s - %s %d", name, base, n); free(stem) {
					break
				}
			}
		}
		stems[i] = stem
		if conflicts[i] == "" {
			taken[place(stem)], p.stems[place(stem)] = orig, orig
			copies = append(copies, orig)
		}
	}
	return stems, conflicts
}

// sameVideo tells whether two files are copies of one. Tags and a cover
// written into the one in the library change its size a little: then the
// picture and the length have to be the same.
func sameVideo(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	if err != nil {
		return false
	}
	diff := max(x.Size(), y.Size()) - min(x.Size(), y.Size())
	if diff == 0 {
		return true
	}
	tool, err := exec.LookPath("ffprobe")
	if err != nil || diff > 16<<20 || diff > x.Size()/50 {
		return false
	}
	p := &prober{tool: tool}
	one, two := p.probe(a), p.probe(b)
	v, w := one.stream("video"), two.stream("video")
	return v != nil && w != nil && v.Codec == w.Codec && v.Width == w.Width && v.Height == w.Height &&
		one.Duration > 0 && (one.Duration-two.Duration).Abs() < 100*time.Millisecond
}

func readDir(dir string) []os.DirEntry {
	entries, _ := os.ReadDir(dir)
	return entries
}

// pictureLabel measures a file whose name says nothing.
func pictureLabel(path string) string {
	tool, err := exec.LookPath("ffprobe")
	if err != nil {
		return ""
	}
	if v := (&prober{tool: tool}).probe(path).stream("video"); v != nil {
		return heightLabel(v.Width, v.Height)
	}
	return ""
}

// ------------------------------------------------------------- catalogue

// main is the version a title is listed as: the item itself, if it is one.
func (it *CatItem) main() *CatItem {
	if it.Main != nil {
		return it.Main
	}
	return it
}

// all are the versions of the title, the main one first.
func (it *CatItem) all() []*CatItem {
	if m := it.main(); len(m.Versions) > 0 {
		return m.Versions
	}
	return []*CatItem{it}
}

// nextTo are the versions of the title lying in the folder of this one.
func (it *CatItem) nextTo() []*CatItem {
	var out []*CatItem
	for _, v := range it.all() {
		if filepath.Dir(v.Path) == filepath.Dir(it.Path) {
			out = append(out, v)
		}
	}
	return out
}

// elsewhere is one version of the title from each of its other folders.
func (it *CatItem) elsewhere() []*CatItem {
	seen := map[string]bool{filepath.Dir(it.Path): true}
	var out []*CatItem
	for _, v := range it.all() {
		if dir := filepath.Dir(v.Path); !seen[dir] {
			seen[dir] = true
			out = append(out, v)
		}
	}
	return out
}

// version is the version of the title with the given ID, or the item itself.
func (it *CatItem) version(id string) *CatItem {
	for _, v := range it.all() {
		if v.ID == id {
			return v
		}
	}
	return it
}

// Files returns the videos of the show, every version of every episode.
func (s *CatShow) Files() []*CatItem {
	var out []*CatItem
	for _, ep := range s.Episodes() {
		out = append(out, ep.all()...)
	}
	return out
}

// groupVersions makes one title of the files of one movie or episode.
func (cat *Catalog) groupVersions() {
	cat.Movies = groupItems(cat.Movies, movieKeys)
	for _, season := range cat.seasons {
		season.Episodes = groupItems(season.Episodes, func(it *CatItem) []string {
			if !it.numbered {
				return nil
			}
			return []string{fmt.Sprintf("%d-%d-%s", it.Episode, max(it.EpisodeEnd, it.Episode), partOf(stemOf(it.Path)))}
		})
	}
}

// movieKeys are what a movie file has in common with its other versions,
// wherever they are: the catalogue numbers, or the same title and year in
// one folder.
func movieKeys(it *CatItem) []string {
	stem, dir := stemOf(it.Path), filepath.Dir(it.Path)
	if partOf(stem) != "" || reNoVersion.MatchString(afterTitle(stem)) {
		return nil
	}
	var keys []string
	if it.IMDb != "" {
		keys = append(keys, "imdb:"+it.IMDb)
	}
	if it.TMDB != "" {
		// With the year: a series kept as one file has a number of its own kind.
		keys = append(keys, fmt.Sprintf("tmdb:%s:%d", it.TMDB, it.Year))
	}
	if t := norm(it.guess.Title); t != "" && it.guess.Year > 0 {
		keys = append(keys, fmt.Sprintf("name:%s:%s:%d", dir, t, it.guess.Year))
	}
	if folder := filepath.Base(dir); reNamedYear.MatchString(folder) {
		if _, ok := givenLabel(stem, folder); ok || stem == folder {
			keys = append(keys, "folder:"+dir)
		}
	}
	return keys
}

// groupItems joins the items that share a key and returns the main ones, in
// the order the titles came. Two IMDb numbers are two titles, whatever else
// they share.
func groupItems(items []*CatItem, keysOf func(*CatItem) []string) []*CatItem {
	leader := make([]int, len(items)) // the first item of the group of each
	var find func(int) int
	find = func(i int) int {
		if leader[i] != i {
			leader[i] = find(leader[i])
		}
		return leader[i]
	}
	byKey := map[string]int{}
	imdb := make([]string, len(items)) // of the group, at its leader
	for i, it := range items {
		leader[i], imdb[i] = i, it.IMDb
		for _, k := range keysOf(it) {
			if j, ok := byKey[k]; ok {
				a, b := find(i), find(j)
				if imdb[a] == "" || imdb[b] == "" || imdb[a] == imdb[b] {
					first, second := min(a, b), max(a, b)
					imdb[first] = firstNonEmpty(imdb[first], imdb[second])
					leader[second] = first
				}
			} else {
				byKey[k] = i
			}
		}
	}
	groups := map[int][]*CatItem{}
	for i, it := range items {
		groups[find(i)] = append(groups[find(i)], it)
	}
	var out []*CatItem
	for i := range items {
		if g := groups[i]; len(g) == 1 {
			out = append(out, g[0])
		} else if len(g) > 1 {
			out = append(out, joinVersions(g))
		}
	}
	return out
}

// joinVersions makes one title of its files and returns the main one: the
// described one, with the plain name, else the best picture its name tells
// of. The choice does not depend on what was added last, so the title keeps
// its address.
func joinVersions(g []*CatItem) *CatItem {
	for _, it := range g {
		stem := stemOf(it.Path)
		label, _ := givenLabel(stem, filepath.Base(filepath.Dir(it.Path)))
		it.Label = firstNonEmpty(label, releaseLabel(stem))
	}
	rank := func(it *CatItem) int {
		for i, w := range versionPictures {
			if strings.Contains(it.Label, w.label) {
				return i
			}
		}
		return len(versionPictures)
	}
	sort.SliceStable(g, func(a, b int) bool {
		x, y := g[a], g[b]
		switch {
		case x.described != y.described:
			return x.described
		case (x.Label == "") != (y.Label == ""):
			return x.Label == ""
		}
		return rank(x) < rank(y)
	})
	main := g[0]
	for _, it := range g[1:] {
		// An episode's label may be anything after the name of the main version.
		if rest, ok := strings.CutPrefix(stemOf(it.Path), stemOf(main.Path)+" - "); ok && it.Kind == kindEpisode {
			it.Label = rest
		}
		main.Poster, main.Backdrop = firstNonEmpty(main.Poster, it.Poster), firstNonEmpty(main.Backdrop, it.Backdrop)
		main.Thumb = firstNonEmpty(main.Thumb, it.Thumb)
	}
	main.Versions = g
	// The others are the same title in all but the file.
	for _, it := range g[1:] {
		file := *it
		*it = *main
		it.Versions, it.Main = nil, main
		it.ID, it.Path, it.Rel, it.Root, it.Size, it.ModTime = file.ID, file.Path, file.Rel, file.Root, file.Size, file.ModTime
		it.Subs, it.Label, it.guess, it.described = file.Subs, file.Label, file.guess, file.described
	}
	return main
}

// versionGroups lists the titles that have versions, by their IDs.
func (cat *Catalog) versionGroups() [][]string {
	var out [][]string
	add := func(it *CatItem) {
		if len(it.Versions) > 1 {
			ids := make([]string, len(it.Versions))
			for i, v := range it.Versions {
				ids[i] = v.ID
			}
			out = append(out, ids)
		}
	}
	for _, it := range cat.Movies {
		add(it)
	}
	for _, show := range cat.Shows {
		for _, ep := range show.Episodes() {
			add(ep)
		}
	}
	return out
}

// versionLabels name the versions of a title for a person: the labels of
// the file names, with the size of the picture where they do not tell it. No
// two are the same.
func (s *Server) versionLabels(it *CatItem) []string {
	all := it.all()
	labels, count := make([]string, len(all)), map[string]int{}
	for i, v := range all {
		label := v.Label
		if !reResolution.MatchString(label) {
			if st := s.lib.Probe(v).stream("video"); st != nil {
				label = strings.TrimSpace(heightLabel(st.Width, st.Height) + " " + label)
			}
		}
		labels[i] = label
		count[label]++
	}
	for i, v := range all {
		if labels[i] == "" || count[labels[i]] > 1 {
			labels[i] = strings.TrimSpace(labels[i] + " " + strings.TrimPrefix(filepath.Ext(v.Path), ".") + " · " + bytesText(v.Size))
		}
	}
	return labels
}

// ---------------------------------------------------------- personal data

// setVersions tells which videos are versions of one title: what a user does
// with one of them holds for all. Marks made while they were still titles of
// their own are brought together.
func (a *Auth) setVersions(groups [][]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.versions
	a.versions = map[string][]string{}
	for _, ids := range groups {
		for _, id := range ids {
			a.versions[id] = ids
		}
		if !slices.Equal(before[ids[0]], ids) {
			a.shareMarks(ids)
		}
	}
}

// shareMarks gives all versions of a title the same marks. The caller holds
// the lock.
func (a *Auth) shareMarks(ids []string) {
	for user, marks := range a.watched {
		var found []*Progress
		for _, id := range ids {
			if p := marks[id]; p != nil {
				found = append(found, p)
			}
		}
		if len(found) == 0 {
			continue
		}
		p := mergeProgress(found)
		for _, id := range ids {
			if old := marks[id]; old != nil && *old == p {
				continue
			}
			if writeProgress(a.conn(), user, id, &p) == nil {
				c := p
				marks[id] = &c
			}
		}
	}
}

// mergeProgress is what a user did with a title, from their marks of its
// versions: the place is where they watched last, nothing else is lost.
func mergeProgress(list []*Progress) Progress {
	sort.SliceStable(list, func(i, j int) bool { return list[i].LastPlayed.After(list[j].LastPlayed) })
	p := *list[0]
	for _, o := range list[1:] {
		p.Played, p.Favorite = p.Played || o.Played, p.Favorite || o.Favorite
		p.PlayCount = max(p.PlayCount, o.PlayCount)
		if p.Rating == 0 {
			p.Rating = o.Rating
		}
		if p.Planned.IsZero() {
			p.Planned = o.Planned
		}
		p.Note = firstNonEmpty(p.Note, o.Note)
	}
	if p.Played {
		p.Planned = time.Time{}
	}
	return p
}
