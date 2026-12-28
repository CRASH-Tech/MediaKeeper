package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Links to a video for players that know nothing of MediaKeeper — VLC, mpv,
// a television's browser: they send no cookie and no token, so the address
// itself has to let them in. A login token in it would give away the whole
// account to whoever sees the address; a link opens one video, for a week.
//
//	/link/{token}/{file name}   the file as it is, with Range
//	/link/{token}/index.m3u8    converted, as HLS
//
// The token says what it opens and is signed, so the server keeps no list of
// links and they outlive its restarts. The signature covers the password
// hash of the user who made the link: a new password cancels their links,
// and so does deleting the account.

const (
	linkLife = 7 * 24 * time.Hour
	// A conversion made for a link ends soon after its player falls silent:
	// the next segment asked for starts it again, wherever that is.
	linkIdle = time.Minute
)

// videoLink is what a link opens.
type videoLink struct {
	item    string // the file
	user    string // who made it; "" for a guest
	hls     bool   // converted; otherwise the file as it is
	audio   int    // with hls: the audio track (ffmpeg's 0:a:N) ...
	burn    int    // ... and the picture subtitles burned in, -1 for none
	expires time.Time
}

// The token: 1 byte of kind, 16 of the file, 16 of the user, 1 of audio, 1 of
// subtitles, 8 of the end, then the signature cut to 16.
const (
	linkBody = 1 + 16 + 16 + 1 + 1 + 8
	linkMAC  = 16
	noBurn   = 255
)

var errLink = errors.New("this link is not valid any more")

// signLink signs the body of a token; false if its user is gone.
func (a *Auth) signLink(body []byte, user string) ([]byte, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	mac := hmac.New(sha256.New, a.linkKey)
	mac.Write(body)
	if user != "" {
		found := false
		for _, u := range a.users {
			if u.ID == user {
				mac.Write([]byte(u.Hash))
				found = true
			}
		}
		if !found {
			return nil, false
		}
	}
	return mac.Sum(nil)[:linkMAC], true
}

// linkToken packs and signs a link.
func (a *Auth) linkToken(l videoLink) (string, error) {
	body := make([]byte, linkBody)
	if l.hls {
		body[0] = 1
	}
	if n, err := hex.Decode(body[1:17], []byte(l.item)); err != nil || n != 16 {
		return "", errNotFound
	}
	if l.user != "" {
		if n, err := hex.Decode(body[17:33], []byte(l.user)); err != nil || n != 16 {
			return "", errors.New("this account cannot make links")
		}
	}
	if l.audio < 0 || l.audio > 255 || l.burn < -1 || l.burn >= noBurn {
		return "", errors.New("no such track")
	}
	body[33], body[34] = byte(l.audio), noBurn
	if l.burn >= 0 {
		body[34] = byte(l.burn)
	}
	binary.BigEndian.PutUint64(body[35:], uint64(l.expires.Unix()))
	mac, ok := a.signLink(body, l.user)
	if !ok {
		return "", errNotFound
	}
	return base64.RawURLEncoding.EncodeToString(append(body, mac...)), nil
}

// readLink checks a token and unpacks it.
func (a *Auth) readLink(token string) (videoLink, error) {
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(data) != linkBody+linkMAC {
		return videoLink{}, errLink
	}
	body := data[:linkBody]
	l := videoLink{hls: body[0] == 1, item: hex.EncodeToString(body[1:17]), user: hex.EncodeToString(body[17:33]),
		audio: int(body[33]), burn: int(body[34]), expires: time.Unix(int64(binary.BigEndian.Uint64(body[35:])), 0)}
	if l.user == strings.Repeat("0", 32) {
		l.user = ""
	}
	if l.burn == noBurn {
		l.burn = -1
	}
	mac, ok := a.signLink(body, l.user)
	if !ok || !hmac.Equal(mac, data[linkBody:]) || time.Now().After(l.expires) {
		return videoLink{}, errLink
	}
	return l, nil
}

// linkAPI serves GET /api/link/{video}?audio={n}&burn={n}: the addresses of
// the file and of its HLS, without the host — the browser knows by which
// name the server is reached.
func (s *Server) linkAPI(w http.ResponseWriter, r *http.Request, it *CatItem, u *User) {
	l := videoLink{item: it.ID, user: u.ID, burn: -1, expires: time.Now().Add(linkLife)}
	if u.Guest {
		l.user = ""
	}
	file, err := s.auth.linkToken(l)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	out := map[string]any{"file": "/link/" + file + "/" + url.PathEscape(filepath.Base(it.Path)), "expires": l.expires.Unix()}
	if s.ffmpeg != "" {
		q := r.URL.Query()
		l.hls = true
		l.audio, _ = strconv.Atoi(q.Get("audio"))
		if q.Get("burn") != "" {
			l.burn, _ = strconv.Atoi(q.Get("burn"))
		}
		hls, err := s.auth.linkToken(l)
		if err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		out["hls"] = "/link/" + hls + "/index.m3u8"
	}
	s.log("%s made a link to %s", u.Name, titleOf(it))
	writeJSON(w, http.StatusOK, out)
}

// serveLink answers whoever has a link.
func (s *Server) serveLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/link/"), "/")
	l, err := s.auth.readLink(token)
	if err != nil || l.user == "" && !s.guestsOn() {
		http.Error(w, errLink.Error(), http.StatusForbidden)
		return
	}
	cat, err := s.lib.Catalog()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	it := cat.items[l.item]
	if it == nil {
		http.Error(w, "this video is not in the library any more", http.StatusNotFound)
		return
	}
	if !l.hls {
		s.serveVideo(w, r, it, s.linkName(l))
		return
	}
	// The link is the viewer: what is played by it ends neither what its
	// maker watches meanwhile nor what is played by another link.
	viewer := &User{ID: "link-" + token, Name: s.linkName(l)}
	v, sess, err := s.hls.forLink(it, viewer, convertOptions{audio: l.audio, burn: l.burn}, name == "index.m3u8")
	switch {
	case err == errBusyConverting:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	case v != nil:
		v.serve(w, r, name)
	default:
		s.hls.serve(w, r, sess, name)
	}
}

// linkName is who a link's viewer is in the log.
func (s *Server) linkName(l videoLink) string {
	for _, u := range s.auth.List() {
		if u.ID == l.user {
			return u.Name + "'s link"
		}
	}
	return "guest's link"
}

// forLink finds the conversion of a link, or starts it. The playlist of a
// whole film is the same every time, so its player may come back after any
// pause; the growing one of a file without an index starts only with its
// playlist.
func (m *hlsManager) forLink(it *CatItem, viewer *User, o convertOptions, playlist bool) (*vodSession, *hlsSession, error) {
	running := func() (*vodSession, *hlsSession) {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, v := range m.vods {
			if v.user == viewer.ID {
				return v, nil
			}
		}
		for _, sess := range m.sessions {
			if sess.user == viewer.ID {
				return nil, sess
			}
		}
		return nil, nil
	}
	if v, sess := running(); v != nil || sess != nil {
		return v, sess, nil
	}
	// Players ask for several segments at once: only the first one starts it.
	m.linkMu.Lock()
	defer m.linkMu.Unlock()
	if v, sess := running(); v != nil || sess != nil {
		return v, sess, nil
	}
	v, err := m.startVOD(it, viewer, 0, o)
	if err == nil {
		v.mu.Lock()
		v.idle = linkIdle
		v.mu.Unlock()
		return v, nil, nil
	}
	if err == errBusyConverting {
		return nil, nil, err
	}
	if !playlist {
		return nil, nil, errors.New("this playback has ended: open the link again")
	}
	sess, err := m.start(it, viewer, 0, o)
	return nil, sess, err
}
