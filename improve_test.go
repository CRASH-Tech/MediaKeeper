package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A scan that is merely old keeps nobody waiting; one known to be wrong does.
func TestRescanInBackground(t *testing.T) {
	r := rescanned[int]{after: time.Hour}
	var scans atomic.Int32
	hold := make(chan struct{})
	slow := func() int { n := int(scans.Add(1)); <-hold; return n }
	quick := func() int { return int(scans.Add(1)) }
	accepted := 0
	accept := func(_, _ int) { accepted++ }
	age := func() { r.mu.Lock(); r.at = r.at.Add(-2 * time.Hour); r.mu.Unlock() }

	if got := r.get(quick, accept); got != 1 {
		t.Fatalf("first scan: %d", got)
	}
	if got := r.get(quick, accept); got != 1 {
		t.Errorf("a fresh value was built again: %d", got)
	}
	age()
	began := time.Now()
	if got := r.get(slow, accept); got != 1 {
		t.Errorf("while the scan runs: %d, want the old value", got)
	}
	if took := time.Since(began); took > 3*rescanPatience {
		t.Errorf("the request waited %v for a slow scan", took)
	}
	if got := r.get(quick, accept); got != 1 || scans.Load() != 2 {
		t.Errorf("a second scan was started next to the first: value %d, scans %d", got, scans.Load())
	}
	// What the running scan finds is out of date by now.
	r.invalidate()
	if got := r.get(quick, accept); got != 3 {
		t.Errorf("after a change: %d, want a new scan", got)
	}
	close(hold)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		running := r.running
		r.mu.Unlock()
		if !running {
			break
		}
	}
	if got := r.get(quick, accept); got != 3 || accepted != 2 {
		t.Errorf("the overtaken scan was put into use: value %d, accepted %d", got, accepted)
	}
	// A quick one is seen by the very request that started it.
	age()
	if got := r.get(quick, accept); got != 4 {
		t.Errorf("a quick scan: %d, want its result at once", got)
	}
}

// A description is parsed once, and again when the file changes.
func TestNFOKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.nfo")
	write := func(title string, age time.Duration) {
		os.WriteFile(path, []byte("<movie><title>"+title+"</title></movie>"), 0o644)
		at := time.Now().Add(-age)
		os.Chtimes(path, at, at)
	}
	write("One", time.Hour)
	first := readNFO(path)
	if first == nil || first.Title != "One" || readNFO(path) != first {
		t.Fatalf("the description is not kept: %+v", first)
	}
	write("Two", time.Minute)
	if got := readNFO(path); got == nil || got.Title != "Two" {
		t.Errorf("after a change: %+v", got)
	}
	// Changed twice within one step of the file system's clock.
	now := time.Now()
	write("Six", 0)
	os.Chtimes(path, now, now)
	readNFO(path)
	write("Ten", 0)
	os.Chtimes(path, now, now)
	if got := readNFO(path); got == nil || got.Title != "Ten" {
		t.Errorf("after two changes at one moment: %+v", got)
	}
	os.Remove(path)
	if got := readNFO(path); got != nil {
		t.Errorf("a deleted description: %+v", got)
	}
}

// What ffprobe measured is still known after a restart, until the file
// changes or goes away.
func TestProbesKept(t *testing.T) {
	db := filepath.Join(t.TempDir(), "mediakeeper.db")
	a, err := OpenAuth(db, "")
	if err != nil {
		t.Fatal(err)
	}
	prober := func(a *Auth) *prober {
		p := &prober{known: map[string]probeInfo{}, queued: map[string]bool{}}
		p.keep(a)
		return p
	}
	mod := time.Unix(1700000000, 123456789)
	film := probeJob{"/films/a.mkv", 1000, mod}
	info := probeInfo{Duration: 90 * time.Minute, Width: 3840, Streams: []streamInfo{{Type: "video", Codec: "hevc", Transfer: "smpte2084"}}}
	p := prober(a)
	p.learned(film, info)
	p.learned(probeJob{"/films/broken.mkv", 5, mod}, probeInfo{})
	p.learned(probeJob{"/films/gone.mkv", 7, mod}, info)
	a.Close()

	if a, err = OpenAuth(db, ""); err != nil {
		t.Fatal(err)
	}
	defer func() { a.Close() }()
	p = prober(a)
	if got, ok := p.get(film.path, film.size, film.mod); !ok || got.Duration != info.Duration || len(got.Streams) != 1 || got.Streams[0].Transfer != "smpte2084" {
		t.Errorf("after a restart: %v %+v", ok, got)
	}
	if _, ok := p.get(film.path, film.size+1, film.mod); ok {
		t.Error("a changed file is taken for the old one")
	}
	if _, ok := p.get("/films/broken.mkv", 5, mod); ok {
		t.Error("an unreadable file is remembered for ever")
	}
	a.pruneProbes(map[string]bool{film.path: true})
	if left := a.probes(); len(left) != 1 {
		t.Errorf("after a file was deleted: %d measurements", len(left))
	}
	// Measured by an earlier version, which asked ffprobe for less.
	a.conn().Exec(`UPDATE probes SET version = ?`, probeVersion-1)
	if left := a.probes(); len(left) != 0 {
		t.Errorf("measurements of an earlier version are used: %d", len(left))
	}
}

// Folders of converted video left by a crash are deleted, those another
// server is using are not.
func TestSweepStreams(t *testing.T) {
	s, srv := serverFixture(t)
	b := newBrowser(t, srv, "boss")
	temp := filepath.Join(t.TempDir(), "made", "here")
	if status, body := b.post("/api/settings", map[string]any{"temp": temp}); status != 200 || !strings.Contains(body, temp) {
		t.Fatalf("the setting: %d %s", status, body)
	}
	if s.tempRoot() != temp {
		t.Fatalf("converted video goes to %s", s.tempRoot())
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o644)
	if status, _ := b.post("/api/settings", map[string]any{"temp": filepath.Join(file, "x")}); status != 400 {
		t.Errorf("a folder that cannot be made: %d", status)
	}
	used, err := s.streamDir()
	if err != nil {
		t.Fatal(err)
	}
	left, _ := s.streamDir()
	other := filepath.Join(temp, "holiday photos")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(left, "seg00001.ts"), []byte("x"), 0o644)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(left, old, old)
	os.Chtimes(other, old, old)
	s.sweepStreams()
	if exists(left) || !exists(used) || !exists(other) {
		t.Errorf("left %v (want false), used %v, other %v (want true)", exists(left), exists(used), exists(other))
	}
}

// Segments far from the viewer are deleted, and made again when they return.
func TestVODTidy(t *testing.T) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg is not installed")
	}
	s, _ := serverFixture(t)
	s.ffmpeg, s.prober.tool = ffmpeg, ffprobe
	avi := filepath.Join(s.firstRoot(), "Long (1999)", "Long (1999).avi")
	os.MkdirAll(filepath.Dir(avi), 0o755)
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=900:s=64x48:r=5", "-c:v", "mpeg4", avi).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	s.refresh()
	cat, _ := s.lib.Catalog()
	var it *CatItem
	for _, m := range cat.Movies {
		if m.Title == "Long" {
			it = m
		}
	}
	v, err := s.hls.startVOD(it, &User{ID: "tester", Name: "tester"}, 0, convertOptions{burn: -1})
	if err != nil {
		t.Fatal(err)
	}
	get := func(n int) string {
		path, err := v.segment(httptest.NewRequest("GET", "/", nil), n)
		if err != nil || !exists(path) {
			t.Fatalf("segment %d: %v", n, err)
		}
		return path
	}
	first := get(0)
	last := len(v.cuts) - 1
	if last < 2*vodKeepBehind {
		t.Fatalf("only %d segments", last)
	}
	get(last)
	v.mu.Lock()
	v.refresh()
	v.tidy()
	kept := len(v.done)
	v.mu.Unlock()
	if exists(first) || kept > vodKeepBehind+vodKeepAhead+1 {
		t.Errorf("the first segment is still there: %v; %d kept", exists(first), kept)
	}
	began := time.Now()
	get(1) // made again
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("a segment that was deleted took %v to come back", took)
	}
	// Nothing lies in the folder but what is accounted for and the run at work.
	v.mu.Lock()
	v.kill()
	files, _ := filepath.Glob(filepath.Join(v.dir, "run*", "seg*.ts"))
	if len(files) != len(v.done) {
		t.Errorf("%d files for %d segments: %s", len(files), len(v.done), fmt.Sprint(files))
	}
	v.mu.Unlock()
}

// The DLNA tree is built from the catalogue's scan, with what it leaves out.
func TestDLNASharesScan(t *testing.T) {
	s, _ := serverFixture(t)
	root := s.libRoots()[0]
	files, err := s.lib.Files(root)
	if err != nil || len(files) == 0 {
		t.Fatalf("files of the scan: %d, %v", len(files), err)
	}
	lib, _ := s.dlna.library()
	if lib.movies+lib.episodes != len(files) {
		t.Errorf("%d movies and %d episodes from %d files", lib.movies, lib.episodes, len(files))
	}
	os.WriteFile(filepath.Join(root.Path, "Brand New (2024).mkv"), []byte("new"), 0o644)
	s.refresh()
	if after, _ := s.dlna.library(); after.movies != lib.movies+1 {
		t.Errorf("a new file does not show: %d movies, before %d", after.movies, lib.movies)
	}
}

// DLNA has no login: it answers the local network only.
func TestDLNALocalOnly(t *testing.T) {
	s, _ := serverFixture(t)
	h := s.Handler()
	for _, c := range []struct {
		from, header string
		want         int
	}{
		{"127.0.0.1:5000", "", 200},
		{"192.168.1.20:5000", "", 200},
		{"10.1.2.3:5000", "", 200},
		{"[fe80::1%eth0]:5000", "", 200},
		{"[fd00::1]:5000", "", 200},
		{"203.0.113.9:5000", "", 403},
		{"[2001:db8::9]:5000", "", 403},
		{"127.0.0.1:5000", "X-Forwarded-For", 403}, // through a reverse proxy
		{"192.168.1.1:5000", "Forwarded", 403},
	} {
		r := httptest.NewRequest("GET", "/rootDesc.xml", nil)
		r.RemoteAddr = c.from
		if c.header != "" {
			r.Header.Set(c.header, "for=192.168.1.20")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("DLNA from %s %s: %d, want %d", c.from, c.header, w.Code, c.want)
		}
	}
	// The rest has a login, and is there for everybody.
	r := httptest.NewRequest("GET", "/api/me", nil)
	r.RemoteAddr = "203.0.113.9:5000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("the web interface from outside: %d", w.Code)
	}
}

// Users see where they are signed in and sign out there; tokens do not leave
// the server, and nobody ends the sessions of others but an administrator.
func TestDevices(t *testing.T) {
	s, srv := serverFixture(t)
	first, second, kid := newBrowser(t, srv, "boss"), newBrowser(t, srv, "boss"), newBrowser(t, srv, "kid")
	_, phone, err := s.auth.Login("boss", "boss-password", "Swiftfin on iPhone")
	if err != nil {
		t.Fatal(err)
	}
	type device struct {
		ID, Name      string
		Created, Used int64
		Current       bool
	}
	list := func(b *browser) []device {
		t.Helper()
		var out []device
		b.json("/api/sessions", &out)
		return out
	}
	devices := list(first)
	if len(devices) != 3 || !devices[0].Current || devices[1].Current || devices[0].Used == 0 {
		t.Fatalf("devices: %+v", devices)
	}
	if _, body := first.get("/api/sessions"); strings.Contains(body, phone) {
		t.Error("the list gives tokens away")
	}
	id := ""
	for _, d := range devices {
		if d.Name == "Swiftfin on iPhone" {
			id = d.ID
		}
	}
	if status, _ := kid.do("DELETE", "/api/sessions/"+id, nil, nil); status != 404 || s.auth.ByToken(phone) == nil {
		t.Errorf("a user ended another's session: %d", status)
	}
	if status, _ := first.do("DELETE", "/api/sessions/"+id, nil, nil); status != 200 || s.auth.ByToken(phone) != nil {
		t.Errorf("signing the phone out: %d", status)
	}
	if status, _ := first.do("DELETE", "/api/sessions", nil, nil); status != 200 || len(list(first)) != 1 {
		t.Errorf("signing out everywhere else: %d, %+v", status, list(first))
	}
	if status, body := second.get("/api/me"); status != 401 {
		t.Errorf("the second browser is still signed in: %s", body)
	}
	kidID := ""
	for _, u := range s.auth.List() {
		if u.Name == "kid" {
			kidID = u.ID
		}
	}
	bossID := s.auth.List()[0].ID
	if status, _ := kid.do("DELETE", "/api/users/"+bossID+"/sessions", nil, nil); status != 403 {
		t.Errorf("a viewer signed the administrator out: %d", status)
	}
	if status, _ := first.do("DELETE", "/api/users/"+kidID+"/sessions", nil, nil); status != 200 || len(s.auth.Devices(kidID, "")) != 0 {
		t.Errorf("signing a user out: %d", status)
	}
	guests := true
	s.live.cfg.Server.Guests = &guests
	if status, _ := kid.get("/api/sessions"); status != 403 {
		t.Errorf("a guest's devices: %d", status)
	}
}

// A database from before the devices list opens, with its sessions.
func TestSessionsOfEarlierVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mediakeeper.db")
	a, err := OpenAuth(path, "")
	if err != nil {
		t.Fatal(err)
	}
	a.SetUser("boss", "secret", true)
	_, token, _ := a.Login("boss", "secret", "web")
	if _, err := a.conn().Exec(`ALTER TABLE sessions DROP COLUMN used`); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if a, err = OpenAuth(path, ""); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	u := a.ByToken(token)
	if u == nil {
		t.Fatal("the session is lost")
	}
	if d := a.Devices(u.ID, token); len(d) != 1 || d[0].Used.IsZero() {
		t.Errorf("devices: %+v", d)
	}
	var used int64
	if a.conn().QueryRow(`SELECT used FROM sessions`).Scan(&used); used == 0 {
		t.Error("the use is not written down")
	}
}

func TestBrowserName(t *testing.T) {
	for agent, want := range map[string]string{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0":           "Edge on Windows",
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36":                   "Chrome on Android",
		"Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0":                                                                  "Firefox on Linux",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15":                   "Safari on Mac",
		"curl/8.0": "Web browser",
	} {
		if got := browserName(agent); got != want {
			t.Errorf("%s: %q, want %q", agent, got, want)
		}
	}
}
