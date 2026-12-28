package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVersionLabels(t *testing.T) {
	for stem, want := range map[string]string{
		"Iron.Man.2008.2160p.UHD.BluRay.HDR.x265": "2160p HDR BluRay",
		"Iron Man (2008) IMAX":                    "IMAX",
		"Iron.Man.2008.1080p.WEB-DL.H.264":        "1080p WEB-DL",
		"Blade_Runner_1982_Director's_Cut_720p":   "Director's Cut 720p",
		"Чужие (1986) Режиссёрская версия 1080p":  "Director's Cut 1080p",
		"Show.S01E02.Extended.Stay.720p.HDTV":     "Extended 720p HDTV",
		"The Extended Family (2024)":              "", // words of the title
		"2012":                                    "",
		"clip 4K":                                 "2160p",
		"Film.2011.BDRemux.1080p.Dolby.Vision":    "1080p DV Remux",
	} {
		if got := releaseLabel(stem); got != want {
			t.Errorf("releaseLabel(%q) = %q, want %q", stem, got, want)
		}
	}
	for _, c := range []struct {
		stem, title, want string
		ok                bool
	}{
		{"Iron Man (2008) - 2160p HDR", "Iron Man (2008)", "2160p HDR", true},
		{"Iron Man (2008) - my own cut", "Iron Man (2008)", "my own cut", true},
		{"Iron Man (2008) [1080p]", "Iron Man (2008)", "1080p", true},
		{"Alien - Covenant", "Alien", "", false},
		{"Alien - Version 2", "Alien", "Version 2", true},
		{"Iron Man 2 (2010)", "Iron Man (2008)", "", false},
		{"Iron Man (2008)", "Iron Man (2008)", "", false},
	} {
		if got, ok := givenLabel(c.stem, c.title); got != c.want || ok != c.ok {
			t.Errorf("givenLabel(%q, %q) = %q, %v", c.stem, c.title, got, ok)
		}
	}
	for stem, want := range map[string]string{
		"Film (1999) cd2": "2", "Film.1999.CD01": "1", "Dune Part 2 (2024) 2160p": "", "Film (1999)": "",
	} {
		if got := partOf(stem); got != want {
			t.Errorf("partOf(%q) = %q, want %q", stem, got, want)
		}
	}
}

// Several files of one movie, or of one episode, are filed together, each
// under its own label; a version that comes later joins them.
func TestVersionsAreFiled(t *testing.T) {
	root := setup(t, Config{TMDBKey: "tmdbkey", Language: "ru-RU"},
		"Iron.Man.2008.1080p.WEB-DL.mkv",
		"Iron.Man.2008.1080p.WEB-DL.ru.srt",
		"Iron.Man.2008.2160p.UHD.BluRay.mkv",
		"Startrek/Star.Trek.Enterprise.s2e01.720p.mkv",
		"Startrek/Star.Trek.Enterprise.s2e01.1080p.x265.mkv",
	)
	out := mustRun(t, "", "-yes", root)
	wantAll(t, "output", out, "and 1 more version(s)")
	film := filepath.Join(root, "Movies", "Железный человек (2008)")
	season := filepath.Join(root, "Shows", "Звёздный путь - Энтерпрайз (2001)", "Season 02")
	episode := "Звёздный путь - Энтерпрайз S02E01 - Ударная волна - Часть 2"
	has := func(paths ...string) {
		t.Helper()
		for _, p := range paths {
			if !exists(p) {
				t.Errorf("missing %s\n  %s", p, strings.Join(tree(t, root), "\n  "))
			}
		}
	}
	has(filepath.Join(film, "Железный человек (2008) - 1080p WEB-DL.mkv"),
		filepath.Join(film, "Железный человек (2008) - 1080p WEB-DL.nfo"),
		filepath.Join(film, "Железный человек (2008) - 1080p WEB-DL.ru.srt"),
		filepath.Join(film, "Железный человек (2008) - 2160p BluRay.mkv"),
		filepath.Join(film, "Железный человек (2008) - 2160p BluRay.nfo"),
		filepath.Join(season, episode+" - 720p.mkv"),
		filepath.Join(season, episode+" - 1080p.mkv"))

	// Everything keeps its name when it is looked up again.
	before := tree(t, root)
	mustRun(t, "", "-yes", "-refresh", root)
	if after := tree(t, root); !slices.Equal(before, after) {
		t.Errorf("a second run renamed files:\n  %s", strings.Join(after, "\n  "))
	}

	// Put right into the folder of the title, and next to the library.
	os.WriteFile(filepath.Join(film, "Iron.Man.2008.Extended.720p.mkv"), []byte("extended"), 0o644)
	os.WriteFile(filepath.Join(root, "Iron.Man.2008.avi"), []byte("no label at all"), 0o644)
	os.WriteFile(filepath.Join(season, "Star.Trek.Enterprise.s2e01.480p.avi"), []byte("small one"), 0o644)
	mustRun(t, "", "-yes", root)
	has(filepath.Join(film, "Железный человек (2008) - Extended 720p.mkv"),
		filepath.Join(film, "Железный человек (2008).avi"),
		filepath.Join(season, episode+" - 480p.avi"))

	// Taken, and nothing to call it by.
	os.WriteFile(filepath.Join(root, "Iron.Man.2008.mkv"), []byte("nothing to call it by"), 0o644)
	// The same file again, and half a film: neither is a version.
	copied, _ := os.ReadFile(filepath.Join(film, "Железный человек (2008) - 2160p BluRay.mkv"))
	os.MkdirAll(filepath.Join(root, "again"), 0o755)
	again := filepath.Join(root, "again", "Iron.Man.2008.1080p.mkv")
	os.WriteFile(again, copied, 0o644)
	half := filepath.Join(root, "Iron.Man.2008.CD2.avi")
	os.WriteFile(half, []byte("the second half of a film"), 0o644)
	out = mustRun(t, "", "-yes", root)
	wantAll(t, "output", out, "already in the library", "already taken")
	has(filepath.Join(film, "Железный человек (2008) - Version 2.mkv"), again, half)
}

// A film downloaded again is known though its copy in the library has got
// tags since.
func TestSameVideo(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if _, perr := exec.LookPath("ffprobe"); err != nil || perr != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	clip := func(name, seconds string) string {
		path := filepath.Join(dir, name)
		if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d="+seconds+":s=640x360:r=25", "-c:v", "mpeg4", "-b:v", "4M", path).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return path
	}
	a, shorter := clip("a.mkv", "10"), clip("c.mkv", "9.8")
	b := filepath.Join(dir, "b.mkv")
	data, _ := os.ReadFile(a)
	os.WriteFile(b, data, 0o644)
	if err := WriteTags(b, &TagInfo{Title: "Film", Description: strings.Repeat("What it is about. ", 40)}); err != nil {
		t.Skipf("no tags here: %v", err)
	}
	if x, _ := os.Stat(a); x != nil {
		if y, _ := os.Stat(b); y.Size() == x.Size() {
			t.Log("the tags did not change the size")
		}
	}
	if !sameVideo(a, b) {
		t.Errorf("a copy with tags is not known")
	}
	if sameVideo(a, shorter) {
		t.Errorf("another video is taken for a copy")
	}
}

// versionsFixture is the server fixture with a second version of the movie
// and of an episode.
func versionsFixture(t *testing.T) (s *Server, boss, kid *browser, film, better string) {
	s, srv := serverFixture(t)
	dir := filepath.Join(s.firstRoot(), "Iron Man (2008)")
	os.WriteFile(filepath.Join(dir, "Iron Man (2008) - 2160p.mkv"), []byte("a better picture"), 0o644)
	os.WriteFile(filepath.Join(s.firstRoot(), "Star Trek - Enterprise (2001)", "Season 02", "Star.Trek.Enterprise.S02E01.2160p.mkv"), []byte("s2e1 again"), 0o644)
	s.refresh()
	return s, newBrowser(t, srv, "boss"), newBrowser(t, srv, "kid"),
		catalogID(kindMovie, filepath.Join("Iron Man (2008)", "Iron Man (2008).mkv")),
		catalogID(kindMovie, filepath.Join("Iron Man (2008)", "Iron Man (2008) - 2160p.mkv"))
}

type versionView struct {
	ID, Title, Plot string
	Position        float64
	Played          bool
	Versions        []struct{ ID, Label string }
}

func TestVersionsInTheLibrary(t *testing.T) {
	s, _, kid, film, better := versionsFixture(t)
	var lib struct {
		Movies []struct {
			ID, Title string
			Versions  int
		}
		Shows []struct {
			Seasons []struct {
				Episodes []struct{ Versions int }
			}
		}
	}
	kid.json("/api/library", &lib)
	if len(lib.Movies) != 2 || lib.Movies[0].ID != film || lib.Movies[0].Versions != 2 || lib.Movies[1].Versions != 0 {
		t.Fatalf("movies: %+v", lib.Movies)
	}
	if e := lib.Shows[0].Seasons[1].Episodes; len(e) != 1 || e[0].Versions != 2 {
		t.Errorf("episodes: %+v", e)
	}

	// The other version is the same movie; its file is its own.
	var v versionView
	kid.json("/api/item/"+better, &v)
	if v.ID != better || v.Title != "Iron Man & Co" || v.Plot == "" || len(v.Versions) != 2 ||
		v.Versions[0].ID != film || v.Versions[1].Label != "2160p" || v.Versions[0].Label == v.Versions[1].Label {
		t.Errorf("the other version: %+v", v)
	}
	if _, body := kid.get("/api/stream/" + better); body != "a better picture" {
		t.Errorf("the file of the version: %q", body)
	}

	// Stopped in one version, resumed in the other.
	kid.post("/api/progress/"+better, map[string]any{"position": 600})
	var main versionView
	kid.json("/api/item/"+film, &main)
	if main.Position != 600 {
		t.Errorf("position in the main version: %v", main.Position)
	}
	s.auth.conn().Exec(`UPDATE history SET watched = 600`) // watched for long enough to be kept
	var history struct{ Entries []struct{ ItemID string } }
	kid.json("/api/history", &history)
	if len(history.Entries) != 1 || history.Entries[0].ItemID != film {
		t.Errorf("history: %+v", history)
	}

	// The main file is deleted: what the user did with the movie stays.
	os.Remove(filepath.Join(s.firstRoot(), "Iron Man (2008)", "Iron Man (2008).mkv"))
	s.refresh()
	var alone versionView
	kid.json("/api/item/"+better, &alone)
	if alone.Position != 600 || alone.Versions != nil {
		t.Errorf("the version left: %+v", alone)
	}
}

// Marks made while two files were titles of their own are brought together
// once they are one.
func TestMarksOfVersionsMerge(t *testing.T) {
	setup(t, Config{})
	a, err := OpenAuth(filepath.Join(t.TempDir(), "users.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	u, err := a.SetUser("someone", "password", true)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.Update(u.ID, "one", func(p *Progress) { p.Rating, p.Note, p.Position, p.LastPlayed = 8, "good", 100, now.Add(-time.Hour) })
	a.Update(u.ID, "two", func(p *Progress) { p.Position, p.Favorite, p.LastPlayed = 900, true, now })
	a.setVersions([][]string{{"one", "two", "three"}})
	for _, id := range []string{"one", "two", "three"} {
		if p := a.Progress(u.ID, id); p.Rating != 8 || p.Note != "good" || !p.Favorite || p.Position != 900 {
			t.Errorf("%s: %+v", id, p)
		}
	}
	// Taking a mark back holds for all, too, and is not undone by a rescan.
	a.Update(u.ID, "three", func(p *Progress) { p.Favorite = false })
	a.setVersions([][]string{{"one", "two", "three"}})
	if a.Progress(u.ID, "one").Favorite {
		t.Errorf("the mark came back")
	}
	if err := a.load(); err != nil || a.Progress(u.ID, "two").Rating != 8 || a.Progress(u.ID, "two").Favorite {
		t.Errorf("after a restart: %v %+v", err, a.Progress(u.ID, "two"))
	}
}

// Files are one title only if they are: not two films in one folder, not
// the halves of one.
func TestWhatIsNoVersion(t *testing.T) {
	root := setup(t, Config{}, "Alien/Alien.mkv", "Alien/Alien - Covenant.mkv",
		"Old (1999)/Old (1999) cd1.avi", "Old (1999)/Old (1999) cd2.avi",
		"Solaris.1972.mkv", "Solaris.2002.mkv",
		"Show/Show.S01E01.mkv", "Show/Show.S01E02.mkv")
	cat := buildCatalog([]Root{{Path: root}})
	if len(cat.Movies) != 6 || len(cat.Shows) != 1 || len(cat.Shows[0].Episodes()) != 2 || len(cat.versionGroups()) != 0 {
		t.Errorf("movies: %d, versions: %v", len(cat.Movies), cat.versionGroups())
	}

	// The same number in two library folders is one movie, two numbers in
	// one folder are two.
	nfo := func(path, imdb string) {
		os.WriteFile(path, []byte(nfoHeader+"<movie><title>Film</title><year>2008</year><uniqueid type=\"imdb\">"+imdb+"</uniqueid></movie>"), 0o644)
	}
	a, b := t.TempDir(), t.TempDir()
	for path, imdb := range map[string]string{
		filepath.Join(a, "Film (2008)"): "tt0000001", filepath.Join(b, "Фильм (2008)"): "tt0000001",
		filepath.Join(a, "Film (2008) - 720p"): "tt0000002",
	} {
		os.WriteFile(path+".mkv", []byte(path), 0o644)
		nfo(path+".nfo", imdb)
	}
	cat = buildCatalog([]Root{{Path: a, HasKey: true}, {Path: b, Key: "b", HasKey: true}})
	if groups := cat.versionGroups(); len(cat.Movies) != 2 || len(groups) != 1 || len(groups[0]) != 2 {
		t.Errorf("two folders: %d movies, %v", len(cat.Movies), groups)
	}
}

// Editing, renaming and identifying a movie take its versions along.
func TestEditingVersions(t *testing.T) {
	s, boss, _, film, better := versionsFixture(t)
	root := s.firstRoot()
	boss.post("/api/mine/"+film, map[string]any{"rating": 9})
	status, body := boss.post("/api/meta/"+better, map[string]any{"title": "Tony", "year": 2009, "plot": "By hand.", "rename": true})
	if status != 200 || strings.Contains(body, "already") {
		t.Fatalf("edit: %d %s", status, body)
	}
	for _, name := range []string{"Tony (2009)", "Tony (2009) - 2160p"} {
		data, _ := os.ReadFile(filepath.Join(root, "Movies", "Tony (2009)", name+".nfo"))
		if !exists(filepath.Join(root, "Movies", "Tony (2009)", name+".mkv")) || !strings.Contains(string(data), "By hand.") {
			t.Errorf("%s: %s\n  %s", name, data, strings.Join(tree(t, root), "\n  "))
		}
	}
	find := func(title string) *CatItem {
		t.Helper()
		cat, _ := s.lib.Catalog()
		for _, it := range cat.Movies {
			if it.Title == title {
				return it
			}
		}
		t.Fatalf("no movie %q\n  %s", title, strings.Join(tree(t, root), "\n  "))
		return nil
	}
	it := find("Tony")
	var u User
	for _, u = range s.auth.List() {
		if u.Name == "boss" {
			break
		}
	}
	for _, v := range it.all() {
		if s.auth.Progress(u.ID, v.ID).Rating != 9 {
			t.Errorf("%s lost its rating", v.Rel)
		}
	}

	// Both are identified as another movie.
	if status, body := boss.post("/api/fix/"+it.ID, resolveRequest{Ref: "tmdb:1726"}); status != 200 {
		t.Fatalf("fix: %d %s", status, body)
	}
	it = find("Железный человек")
	if len(it.Versions) != 2 || exists(filepath.Join(root, "Movies", "Tony (2009)")) {
		t.Errorf("after the fix:\n  %s", strings.Join(tree(t, root), "\n  "))
	}
	// One of them turns out to be another movie after all.
	if status, body := boss.post("/api/fix/"+it.Versions[1].ID, resolveRequest{Ref: "tmdb:777", Only: true}); status != 200 {
		t.Fatalf("fix one version: %d %s", status, body)
	}
	if find("Железный человек").Versions != nil || find("Мятеж").Versions != nil ||
		filepath.Dir(filepath.Dir(find("Мятеж").Path)) != filepath.Join(root, "Movies") {
		t.Errorf("after splitting:\n  %s", strings.Join(tree(t, root), "\n  "))
	}

	// An episode's description goes to all of its versions.
	cat, _ := s.lib.Catalog()
	ep := cat.Shows[0].Seasons[1].Episodes[0]
	if status, body := boss.post("/api/meta/"+ep.ID, map[string]string{"title": "Renamed", "plot": "New."}); status != 200 {
		t.Fatalf("episode: %d %s", status, body)
	}
	for _, v := range ep.all() {
		if data, _ := os.ReadFile(episodeNFOPath(v)); !strings.Contains(string(data), "Renamed") || !strings.Contains(string(data), "<season>2</season>") {
			t.Errorf("%s: %s", v.Rel, data)
		}
	}
}

// Jellyfin apps see one title with several media sources, and get the file
// of the one they ask for.
func TestVersionsInJellyfin(t *testing.T) {
	_, _, b, film, better := versionsFixture(t)
	app := `MediaBrowser Client="Test", Device="Test", DeviceId="t", Version="1"`
	var login struct{ AccessToken string }
	_, body := b.do("POST", "/Users/AuthenticateByName", map[string]string{"Username": "kid", "Pw": "kid-password"}, map[string]string{"Authorization": app})
	mustUnmarshal(t, body, &login)
	auth := map[string]string{"Authorization": app + `, Token="` + login.AccessToken + `"`}
	type source struct{ Id, Name string }
	type item struct {
		Id               string
		MediaSourceCount int
		MediaSources     []source
	}
	for _, id := range []string{film, better} {
		var it item
		_, body = b.do("GET", "/Items/"+id, nil, auth)
		mustUnmarshal(t, body, &it)
		if it.Id != film || it.MediaSourceCount != 2 || len(it.MediaSources) != 2 || it.MediaSources[0].Id != film || it.MediaSources[1] != (source{better, "2160p"}) {
			t.Errorf("item %s: %+v", id, it)
		}
	}
	var list struct{ TotalRecordCount int }
	_, body = b.do("GET", "/Items?Recursive=true&IncludeItemTypes=Movie", nil, auth)
	mustUnmarshal(t, body, &list)
	if list.TotalRecordCount != 2 {
		t.Errorf("movies listed: %d", list.TotalRecordCount)
	}

	var play struct {
		MediaSources  []source
		PlaySessionId string
	}
	_, body = b.do("POST", "/Items/"+film+"/PlaybackInfo", map[string]any{"MediaSourceId": better}, auth)
	mustUnmarshal(t, body, &play)
	if len(play.MediaSources) != 1 || play.MediaSources[0].Id != better {
		t.Errorf("playback of a version: %+v", play)
	}
	plain := &browser{t: t, base: b.base, http: b.http}
	for path, want := range map[string]string{
		"/Videos/" + film + "/stream?static=true&MediaSourceId=" + better + "&PlaySessionId=" + play.PlaySessionId: "a better picture",
		"/Videos/" + film + "/stream?static=true&PlaySessionId=" + play.PlaySessionId:                              "0123456789",
		"/Videos/" + better + "/stream.mkv?static=true&PlaySessionId=" + play.PlaySessionId:                        "a better picture",
	} {
		if status, got := plain.get(path); status != 200 || got != want {
			t.Errorf("%s: %d %q", path, status, got)
		}
	}
	// One title among those to go on with.
	b.do("POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": film, "MediaSourceId": better, "PositionTicks": 600 * 10_000_000}, auth)
	_, body = b.do("GET", "/UserItems/Resume", nil, auth)
	mustUnmarshal(t, body, &list)
	if list.TotalRecordCount != 1 {
		t.Errorf("to go on with: %s", body)
	}
}

func TestVersionsOnATelevision(t *testing.T) {
	s, _, _, _, _ := versionsFixture(t)
	lib := buildLibrary(s.libRoots(), scanRoot)
	var titles []string
	for _, n := range lib.nodes[dlnaMoviesID].Children {
		titles = append(titles, n.Title)
	}
	seen := map[string]bool{}
	for _, title := range titles {
		if seen[title] {
			t.Errorf("two entries called %q", title)
		}
		seen[title] = true
	}
	if len(titles) != 3 {
		t.Errorf("movies: %q", titles)
	}
}
