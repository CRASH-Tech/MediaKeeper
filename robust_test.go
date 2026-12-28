package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A folder that cannot be read, or a library folder that is gone, does not
// keep the rest of the library from showing.
func TestUnreadableFolders(t *testing.T) {
	root, second := t.TempDir(), filepath.Join(t.TempDir(), "disk2")
	writeFile(t, filepath.Join(root, "Iron Man (2008).mkv"), "x")
	writeFile(t, filepath.Join(second, "Fargo (1996).mkv"), "x")
	closed := filepath.Join(root, "lost+found")
	os.Mkdir(closed, 0o000)
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	if files, err := Scan(root); err != nil || len(files) != 1 {
		t.Errorf("with a closed folder inside: %d files, %v", len(files), err)
	}
	if _, err := Scan(filepath.Join(root, "nowhere")); err == nil {
		t.Error("a root that is not there gives no error")
	}

	var logged []string
	l := NewLibrary([]Root{{Path: root}, {Path: second}}, newProber())
	l.log = func(f string, args ...any) { logged = append(logged, f) }
	if cat, err := l.Catalog(); err != nil || len(cat.Movies) != 2 {
		t.Fatalf("both folders: %v", err)
	}
	os.RemoveAll(second)
	writeFile(t, filepath.Join(root, "Heat (1995).mkv"), "x")
	l.Invalidate()
	cat, err := l.Catalog()
	if err != nil || len(cat.Movies) != 2 || cat.Movies[0].Title != "Heat" {
		t.Errorf("a film added while another folder is gone: %d movies, %v", len(cat.Movies), err)
	}
	if !slices.ContainsFunc(logged, func(s string) bool { return strings.Contains(s, "cannot be read") }) {
		t.Errorf("nothing said about the folder: %q", logged)
	}
	if n := len(buildLibrary(l.roots, scanRoot).nodes[dlnaMoviesID].Children); n != 2 {
		t.Errorf("DLNA shows %d movies", n)
	}
}

// A library folder that appears after the start (a disk mounted late) is
// taken into use.
func TestFolderAppearsLater(t *testing.T) {
	s, _ := serverFixture(t)
	late := filepath.Join(t.TempDir(), "late")
	s.live.mu.Lock()
	s.live.cfg.Libraries = append(s.live.cfg.Libraries, Root{Path: late, Key: "late", HasKey: true})
	s.live.mu.Unlock()
	s.rootsBack()
	if n := len(s.libRoots()); n != 1 {
		t.Fatalf("before it is there: %d folders", n)
	}
	writeFile(t, filepath.Join(late, "Fargo (1996).mkv"), "x")
	s.rootsBack()
	cat, _ := s.lib.Catalog()
	if len(s.libRoots()) != 2 || !slices.ContainsFunc(cat.Movies, func(it *CatItem) bool { return it.Title == "Fargo" }) {
		t.Errorf("the folder is not used: %v", s.libRoots())
	}
}

// Kodi and tinyMediaManager write both dates into one file.
func TestDateOfNFO(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Show", "Show S01E01.mkv"), "x")
	writeFile(t, filepath.Join(root, "Show", "Show S01E01.nfo"), nfoHeader+"<episodedetails><title>A</title><season>1</season><episode>1</episode>"+
		"<premiered>2001-09-01</premiered><aired>2001-09-26</aired></episodedetails>")
	cat := buildCatalog([]Root{{Path: root}})
	if ep := cat.Shows[0].Episodes()[0]; ep.Date != "2001-09-26" || ep.Year != 2001 {
		t.Errorf("date %q, year %d", ep.Date, ep.Year)
	}
}

func TestSubtitleEncodings(t *testing.T) {
	const want = "«Да» — это №1… Ёж"
	file := filepath.Join(t.TempDir(), "a.srt")
	utf16le := []byte{0xFF, 0xFE}
	for _, u := range utf16.Encode([]rune(want)) {
		utf16le = append(utf16le, byte(u), byte(u>>8))
	}
	for name, data := range map[string][]byte{
		"UTF-8":        []byte(want),
		"Windows-1251": {0xAB, 0xC4, 0xE0, 0xBB, ' ', 0x97, ' ', 0xFD, 0xF2, 0xEE, ' ', 0xB9, '1', 0x85, ' ', 0xA8, 0xE6},
		"UTF-16":       utf16le,
	} {
		os.WriteFile(file, data, 0o644)
		if got, err := subtitleText(file); err != nil || got != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if len(cp1251) != 64 {
		t.Errorf("the table has %d characters", len(cp1251))
	}
}

func TestAccountsGuarded(t *testing.T) {
	s, srv := serverFixture(t)
	boss, kid := newBrowser(t, srv, "boss"), newBrowser(t, srv, "kid")
	user := func(name, password string, admin bool) (int, string) {
		return boss.post("/api/users", map[string]any{"name": name, "password": password, "admin": admin})
	}
	if status, _ := user(" Boss ", "", false); status != 400 {
		t.Errorf("an administrator demoted themselves: %d", status)
	}
	if _, err := s.auth.SetUser("boss", "", false); err == nil {
		t.Error("the only administrator was demoted")
	}
	if status, _ := user("kid", "abc", false); status != 400 {
		t.Errorf("a password of three characters: %d", status)
	}
	signedIn := func(b *browser) bool {
		_, body := b.get("/api/me")
		return !strings.Contains(body, `"guest":true`) && strings.Contains(body, `"name"`)
	}
	if status, body := user("kid", "new-password", false); status != 200 {
		t.Fatalf("new password: %d %s", status, body)
	}
	if signedIn(kid) {
		t.Error("the old session lives on after a new password")
	}
	if status, _ := user("boss", "another-password", true); status != 200 || !signedIn(boss) {
		t.Error("changing one's own password signs one out")
	}
}

// Wrong password or unknown name: the answer takes as long.
func TestLoginTiming(t *testing.T) {
	s, _ := serverFixture(t)
	old := pbkdf2Rounds
	pbkdf2Rounds = 100_000
	defer func() { pbkdf2Rounds = old }()
	s.auth.SetUser("real", "real-password", false)
	took := func(name string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			s.auth.Login(name, "wrong", "")
			best = min(best, time.Since(start))
		}
		return best
	}
	if known, unknown := took("real"), took("nobody"); unknown < known/3 {
		t.Errorf("known name %v, unknown %v", known, unknown)
	}
}

// What was downloaded and could not be filed is not thrown away.
func TestDownloadKept(t *testing.T) {
	s, srv := serverFixture(t)
	boss := newBrowser(t, srv, "boss")
	add := func(id string, files ...string) *Download {
		dl := &Download{ID: id, Name: id, State: stateOrganizing, dir: filepath.Join(s.dl.dir, id)}
		for _, f := range files {
			writeFile(t, filepath.Join(dl.dir, f), f)
		}
		s.dl.mu.Lock()
		s.dl.list = append(s.dl.list, dl)
		s.dl.mu.Unlock()
		s.dl.organize(dl)
		return dl
	}
	if dl := add("archive", "film.rar"); dl.State != stateError || !exists(filepath.Join(dl.dir, "film.rar")) {
		t.Errorf("no video inside: %+v", dl)
	}
	if status, _ := boss.do("DELETE", "/api/downloads/archive", nil, nil); status != 200 || exists(filepath.Join(s.dl.dir, "archive")) {
		t.Error("the files of a removed entry stay")
	}

	sources := s.config().Sources
	set := func(list []string) { s.live.mu.Lock(); s.live.cfg.Sources = list; s.live.mu.Unlock() }
	set([]string{"nosuch"})
	dl := add("settings", "Iron.Man.2008.mkv")
	if !dl.Kept || !exists(filepath.Join(dl.dir, "Iron.Man.2008.mkv")) {
		t.Fatalf("a mistake in the settings: %+v", dl)
	}
	set(sources)
	if status, body := boss.post("/api/downloads/settings/retry", nil); status != 200 {
		t.Fatalf("retry: %d %s", status, body)
	}
	waitDownloads(t, boss)
	if dl.State != stateDone {
		t.Errorf("tried again: %+v", dl)
	}
}

func TestSamplesRemoved(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "Film.2020.mkv"), "the film itself")
	writeFile(t, filepath.Join(dir, "Sample", "film-sample.mkv"), "x")
	removeSamples(dir)
	if files, _ := Scan(dir); len(files) != 1 {
		t.Errorf("the sample stays: %d files", len(files))
	}
	alone := t.TempDir()
	writeFile(t, filepath.Join(alone, "The.Sample.2020.mkv"), "x")
	removeSamples(alone)
	if files, _ := Scan(alone); len(files) != 1 {
		t.Error("a film with the word in its title is deleted")
	}
}

// The list kept in what was the first library folder is found again.
func TestDownloadsFollowTheFirstFolder(t *testing.T) {
	s, _ := serverFixture(t)
	old := s.firstRoot()
	writeFile(t, filepath.Join(old, incomingDir, "w", "Some.Film.2020.mkv"), "x")
	writeFile(t, filepath.Join(old, incomingDir, downloadsFile), `[{"id":"w","name":"w","state":"attention"}]`)
	first := t.TempDir()
	s.setRoots([]Root{{Path: first}, {Path: old, Key: "old", HasKey: true}}, "")
	dl := NewDownloads(s).find("w")
	if dl == nil || dl.dir != filepath.Join(old, incomingDir, "w") {
		t.Fatalf("the waiting download is lost: %+v", dl)
	}
	if !exists(filepath.Join(first, incomingDir, downloadsFile)) || exists(filepath.Join(old, incomingDir, downloadsFile)) {
		t.Error("the list did not move")
	}
}

// aria2 is started again after it died, and a missing one is looked for again.
func TestAriaRestarts(t *testing.T) {
	tool, err := exec.LookPath("aria2c")
	if err != nil {
		t.Skip("aria2c is not installed")
	}
	s, _ := serverFixture(t)
	if _, err := s.dl.aria2(); err == nil {
		t.Fatal("aria2c found in an empty PATH")
	}
	t.Setenv("PATH", filepath.Dir(tool))
	a, err := s.dl.aria2()
	if err != nil {
		t.Fatalf("installed meanwhile: %v", err)
	}
	a.cmd.Process.Kill()
	<-a.exited
	if b, err := s.dl.aria2(); err != nil || b == a || b.call(nil, "aria2.getVersion") != nil {
		t.Errorf("after it died: %v", err)
	}
}

// An episode whose number only its .nfo knows can be identified anew.
func TestFixEpisodeKnownByNFO(t *testing.T) {
	s, _ := serverFixture(t)
	dir := filepath.Join(s.firstRoot(), "Star Trek - Enterprise (2001)", "Season 01")
	writeFile(t, filepath.Join(dir, "Pilot.mkv"), "pilot")
	writeFile(t, filepath.Join(dir, "Pilot.nfo"), nfoHeader+"<episodedetails><title>Pilot</title><season>1</season><episode>5</episode></episodedetails>")
	s.refresh()
	cat, _ := s.lib.Catalog()
	if _, err := s.fix(cat.Shows[0].ID, resolveRequest{Source: "tvmaze", ID: "714", Kind: kindTV}, fixOptions{}); err != nil {
		t.Fatal(err)
	}
	cat, _ = s.lib.Catalog()
	for _, ep := range cat.Shows[0].Episodes() {
		if ep.Episode == 5 && ep.Season.Number == 1 && strings.Contains(ep.Path, "S01E05") {
			return
		}
	}
	t.Errorf("the pilot is not there:\n  %s", strings.Join(tree(t, s.firstRoot()), "\n  "))
}

// While tags are written into a file it is not renamed; a file renamed all
// the same does not come back under its old name.
func TestRenameWhileTagging(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	s, _ := serverFixture(t)
	cat, _ := s.lib.Catalog()
	it := cat.Movies[0]
	fileTags.mu.Lock()
	fileTags.busy[it.Path] = true
	fileTags.mu.Unlock()
	if _, ferr := s.fix(it.ID, resolveRequest{Ref: "tt0371746"}, fixOptions{}); ferr != errTagsBeingWritten {
		t.Errorf("fix during the writing: %v", ferr)
	}
	fileTags.mu.Lock()
	delete(fileTags.busy, it.Path)
	fileTags.mu.Unlock()

	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir, bin := t.TempDir(), t.TempDir()
	file := filepath.Join(dir, "Old.mp4")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x64:r=5", "-c:v", "mpeg4", file).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// An ffmpeg that finds the file renamed when it is done.
	writeFile(t, filepath.Join(bin, "ffmpeg"), "#!/bin/sh\n"+ffmpeg+" \"$@\" && /bin/mv \""+file+"\" \""+filepath.Join(dir, "New.mp4")+"\"\n")
	os.Chmod(filepath.Join(bin, "ffmpeg"), 0o755)
	t.Setenv("PATH", bin)
	if err := WriteTags(file, &TagInfo{Title: "Old"}); err == nil {
		t.Error("no error about the moved file")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "New.mp4" {
		t.Errorf("left: %v", left)
	}
}

func TestEditKeepsTheDate(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	file := filepath.Join(t.TempDir(), "a.mp4")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=64x64:r=5", "-c:v", "mpeg4", file).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(file, old, old)
	if err := writeKeepingDate(file, &TagInfo{Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(file); !st.ModTime().Equal(old) {
		t.Errorf("the date became %v", st.ModTime())
	}
}

// The organizer keeps to the kind of a folder: nothing among movies is an
// episode.
func TestOrganizeMoviesFolder(t *testing.T) {
	root := setup(t, Config{TMDBKey: "tmdbkey"}, "10x10.mkv")
	if out := mustRun(t, "", "-dry-run", "-yes", "-movies", root); strings.Contains(out, "episode") {
		t.Errorf("a movie is taken for an episode:\n%s", out)
	}
}

// After a jump back, ffmpeg makes only what is missing before the part made
// earlier; segments of that part do not count as its progress.
func TestVODRunsDoNotMix(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("/bin/sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	v := &vodSession{cmd: cmd, exited: exited, runFrom: 95, runTo: 94, runDir: dir, done: map[int]string{}}
	for n := 100; n <= 160; n++ {
		v.done[n] = "earlier"
	}
	writeFile(t, filepath.Join(dir, "list.csv"), "seg00095.ts,0,6\nseg00096.ts,6,12\n")
	v.refresh()
	if v.runTo != 96 || v.cmd == nil || v.done[96] != filepath.Join(dir, "seg00096.ts") {
		t.Errorf("two segments made: runTo %d", v.runTo)
	}
	writeFile(t, filepath.Join(dir, "list.csv"), "seg00095.ts,0,6\nseg00096.ts,6,12\nseg00097.ts,12,18\nseg00098.ts,18,24\nseg00099.ts,24,30\n")
	v.refresh()
	if v.cmd != nil || v.done[100] != "earlier" {
		t.Error("ffmpeg goes on over what is made already")
	}
}

func TestPicturesOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<!DOCTYPE html><html>blocked")) }))
	defer srv.Close()
	dst := filepath.Join(t.TempDir(), "poster.jpg")
	if err := DownloadFile(srv.URL+"/p.jpg", dst); err == nil || exists(dst) {
		t.Errorf("a web page saved as a poster: %v", err)
	}
	if got := NewTMDB("k", "", "", "https://image.tmdb.org/t/p/").image("/a.jpg"); got != "https://image.tmdb.org/t/p/original/a.jpg" {
		t.Errorf("TMDB image: %s", got)
	}
}

// An app that stops without saying where does not lose the place.
func TestStoppedWithoutPosition(t *testing.T) {
	s, srv := serverFixture(t)
	kid := newBrowser(t, srv, "kid")
	cat, _ := s.lib.Catalog()
	id, user := cat.Movies[0].ID, s.auth.find("kid").ID
	s.auth.Update(user, id, func(p *Progress) { p.Position = 1500 })
	if status, _ := kid.post("/Sessions/Playing/Stopped", map[string]any{"ItemId": id}); status != 204 {
		t.Fatalf("stopped: %d", status)
	}
	if p := s.auth.Progress(user, id); p.Position != 1500 {
		t.Errorf("the position became %v", p.Position)
	}
}

func TestCopyAcross(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a.mkv"), filepath.Join(dir, "b.mkv")
	writeFile(t, src, "film")
	if err := copyAcross(Move{src, dst}); err != nil || exists(src) || mustRead(t, dst) != "film" {
		t.Errorf("copied: %v", err)
	}
	writeFile(t, src, "other")
	if err := copyAcross(Move{src, dst}); err == nil || !exists(src) || mustRead(t, dst) != "film" {
		t.Errorf("over a file: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 2 {
		t.Errorf("left: %v", left)
	}
}
