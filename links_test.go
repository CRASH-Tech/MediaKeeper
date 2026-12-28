package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type linkView struct {
	File, HLS string
	Expires   int64
}

// A link opens its video to whoever has it, and nothing else; it ends with
// its week, with the password it was made under and with the account.
func TestLinks(t *testing.T) {
	s, srv := serverFixture(t)
	cat, _ := s.lib.Catalog()
	it := cat.Movies[0]
	kid, plain := newBrowser(t, srv, "kid"), newBrowser(t, srv, "")
	link := func(b *browser) linkView {
		t.Helper()
		var l linkView
		b.json("/api/link/"+it.ID, &l)
		return l
	}
	opens := func(path string) int {
		t.Helper()
		status, _ := plain.do("GET", path, nil, map[string]string{"Range": "bytes=0-3"})
		return status
	}
	l := link(kid)
	if !strings.HasPrefix(l.File, "/link/") || filepath.Ext(l.File) != filepath.Ext(it.Path) || l.HLS != "" { // no ffmpeg here
		t.Fatalf("link: %+v", l)
	}
	if left := time.Until(time.Unix(l.Expires, 0)); left < linkLife-time.Minute || left > linkLife {
		t.Errorf("it lasts %v", left)
	}
	if status := opens(l.File); status != http.StatusPartialContent {
		t.Errorf("without signing in: %d", status)
	}
	if status, _ := plain.post(l.File, nil); status != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", status)
	}

	// The token is no login, and cannot be made or changed by others.
	token := strings.Split(l.File, "/")[2]
	if status, _ := plain.get("/api/library?api_key=" + token); status != http.StatusUnauthorized {
		t.Errorf("as a login: %d", status)
	}
	if status, _ := plain.get("/api/link/" + it.ID); status != http.StatusUnauthorized {
		t.Errorf("a stranger makes a link: %d", status)
	}
	for i := range token {
		c := byte('A')
		if token[i] == c {
			c = 'Q'
		}
		if status := opens("/link/" + token[:i] + string(c) + token[i+1:] + "/x.mkv"); status != http.StatusForbidden {
			t.Fatalf("changed at %d: %d", i, status)
		}
	}
	for _, path := range []string{"/link/", "/link/x/x.mkv", "/link/" + token[:20] + "/x.mkv"} {
		if status := opens(path); status != http.StatusForbidden {
			t.Errorf("%s: %d", path, status)
		}
	}
	user := s.auth.ByToken(kid.cookie("mk_token"))
	late, err := s.auth.linkToken(videoLink{item: it.ID, user: user.ID, burn: -1, expires: time.Now().Add(-time.Second)})
	if err != nil || opens("/link/"+late+"/x.mkv") != http.StatusForbidden {
		t.Errorf("an old link opens (%v)", err)
	}
	for _, bad := range []videoLink{{item: it.ID, audio: 256, burn: -1}, {item: it.ID, burn: 255}, {item: "x"}} {
		if _, err := s.auth.linkToken(bad); err == nil {
			t.Errorf("a link of %+v", bad)
		}
	}

	// A new password, and the end of the account.
	s.auth.SetUser("kid", "another-password", false)
	if status := opens(l.File); status != http.StatusForbidden {
		t.Errorf("after a new password: %d", status)
	}
	l = link(kid)
	if status := opens(l.File); status != http.StatusPartialContent {
		t.Errorf("made after it: %d", status)
	}
	s.auth.DeleteUser(user.ID)
	if status := opens(l.File); status != http.StatusForbidden {
		t.Errorf("of a deleted account: %d", status)
	}

	// Guests may watch, so they may have links — while guests are let in.
	guests := true
	s.live.cfg.Server.Guests = &guests
	l = link(plain)
	if status := opens(l.File); status != http.StatusPartialContent {
		t.Errorf("a guest's link: %d", status)
	}
	guests = false
	if status := opens(l.File); status != http.StatusForbidden {
		t.Errorf("a guest's link without guests: %d", status)
	}
}

// Links outlive a restart: the key they are signed with is in the database.
func TestLinkKeyIsKept(t *testing.T) {
	pbkdf2Rounds = 1
	path := filepath.Join(t.TempDir(), "mediakeeper.db")
	a, err := OpenAuth(path, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := a.SetUser("viewer", "secret", false)
	want := videoLink{item: strings.Repeat("ab", 16), user: u.ID, hls: true, audio: 2, burn: 0, expires: time.Unix(time.Now().Unix()+60, 0)}
	token, err := a.linkToken(want)
	a.Close()
	if err != nil {
		t.Fatal(err)
	}
	if a, err = OpenAuth(path, ""); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if got, err := a.readLink(token); err != nil || got != want {
		t.Errorf("after a restart: %+v, %v", got, err)
	}
}

// The HLS of a link: the whole film, still there after its player was
// paused for so long that the conversion had ended.
func TestLinkHLS(t *testing.T) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg is not installed")
	}
	s, srv := serverFixture(t) // (it empties PATH)
	s.ffmpeg, s.prober.tool = ffmpeg, ffprobe
	ids := map[string]string{}
	for _, name := range []string{"Clip (2020).mkv", "Plain (2021).mp4"} {
		title := strings.TrimSuffix(name, filepath.Ext(name))
		film := filepath.Join(s.firstRoot(), title, name)
		os.MkdirAll(filepath.Dir(film), 0o755)
		if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=d=40:s=320x240:r=25", "-f", "lavfi", "-i", "sine=d=40",
			"-c:v", "libx264", "-g", "50", "-c:a", "aac", "-shortest", film).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	s.refresh()
	cat, _ := s.lib.Catalog()
	for _, it := range cat.Movies {
		ids[it.Title] = it.ID
	}
	kid, plain := newBrowser(t, srv, "kid"), newBrowser(t, srv, "")
	var l linkView
	kid.json("/api/link/"+ids["Clip"], &l)
	status, playlist := plain.get(l.HLS)
	if status != 200 || !strings.HasSuffix(playlist, "#EXT-X-ENDLIST\n") || strings.Count(playlist, "#EXTINF") != 7 {
		t.Fatalf("%s: %d\n%s", l.HLS, status, playlist)
	}
	base := strings.TrimSuffix(l.HLS, "index.m3u8")
	segment := func(n int) string { return base + fmt.Sprintf("seg%05d.ts", n) }
	cuts := []float64{0, 6, 12, 18, 24, 30, 36}
	checkSegments(t, ffprobe, plain, segment, cuts, 0, 1)
	if len(s.hls.vods) != 1 {
		t.Errorf("%d conversions of one link", len(s.hls.vods))
	}
	s.hls.stopAll() // as after a minute of silence
	checkSegments(t, ffprobe, plain, segment, cuts, 4, 2)
	s.hls.stopAll()

	// H.264 in an MP4 has no index the server reads: the growing playlist.
	var m linkView
	kid.json("/api/link/"+ids["Plain"], &m)
	if status, playlist := plain.get(m.HLS); status != 200 || !strings.Contains(playlist, "seg00000.ts") {
		t.Fatalf("MP4: %d\n%s", status, playlist)
	}
	first := strings.TrimSuffix(m.HLS, "index.m3u8") + "seg00000.ts"
	if status, body := plain.get(first); status != 200 || len(body) < 1000 {
		t.Errorf("MP4, the first segment: %d, %d bytes", status, len(body))
	}
	s.hls.stopAll()
	if status, _ := plain.get(first); status == 200 {
		t.Error("a segment of a growing playlist that has ended")
	}
}

// cookie is a cookie the server gave this browser.
func (b *browser) cookie(name string) string {
	req, _ := http.NewRequest("GET", b.base+"/", nil)
	for _, c := range b.http.Jar.Cookies(req.URL) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}
