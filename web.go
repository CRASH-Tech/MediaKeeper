package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// The API of the built-in web interface. Everything needs a login; the
// download and user endpoints need an administrator.

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
		return errors.New("malformed request")
	}
	return nil
}

// guest is the visitor who has not signed in: they may browse and watch.
// A cookie tells one guest's browser from another's, so that their video
// conversions do not end each other's.
func (s *Server) guest(w http.ResponseWriter, r *http.Request) *User {
	id := ""
	if c, err := r.Cookie("mk_guest"); err == nil && len(c.Value) == 32 {
		id = c.Value
	} else {
		id = randomHex(16)
		http.SetCookie(w, &http.Cookie{Name: "mk_guest", Value: id, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600})
	}
	return &User{ID: "guest-" + id, Name: "guest", Guest: true}
}

func userJSON(u *User) map[string]any {
	return map[string]any{"id": u.ID, "name": u.Name, "admin": u.Admin}
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	arg := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}

	if parts[0] == "login" && r.Method == http.MethodPost {
		var req struct{ Username, Password string }
		if err := readJSON(r, &req); err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		u, token, err := s.login(r, req.Username, req.Password, browserName(r.UserAgent()))
		if err != nil {
			status := http.StatusUnauthorized
			if err == errTooManyLogins {
				status = http.StatusTooManyRequests
			}
			apiError(w, status, err)
			return
		}
		// Strict: the cookie is never sent by requests other sites make.
		http.SetCookie(w, &http.Cookie{Name: "mk_token", Value: token, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteStrictMode, MaxAge: 365 * 24 * 3600})
		writeJSON(w, http.StatusOK, userJSON(u))
		return
	}

	// The first start, before there is any account: the setup, and the
	// folders of the server to choose library folders from.
	if parts[0] == "setup" {
		s.setupAPI(w, r)
		return
	}
	if parts[0] == "settings" && arg(1) == "folders" && !s.auth.HasUsers() {
		s.foldersAPI(w, r)
		return
	}

	u := s.user(r)
	if u == nil && s.guestsOn() {
		u = s.guest(w, r)
	}
	if u == nil {
		apiError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	switch parts[0] {
	case "me":
		me := userJSON(u)
		me["guest"] = u.Guest
		writeJSON(w, http.StatusOK, me)
		return
	case "logout":
		if !u.Guest {
			s.log("%s signed out from %s", u.Name, clientIP(r))
		}
		s.auth.Logout(s.token(r))
		http.SetCookie(w, &http.Cookie{Name: "mk_token", Path: "/", MaxAge: -1})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	case "downloads":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can download"))
			return
		}
		s.dl.api(w, r, parts[1:])
		return
	case "fix":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can change titles"))
			return
		}
		name := s.nameOf(arg(1))
		told(w, func(w http.ResponseWriter) { s.fixAPI(w, r, arg(1), arg(2)) }, func() {
			if r.Method == http.MethodPost {
				s.log("%s identified %s anew", u.Name, name)
			}
		})
		return
	case "hls":
		s.hls.api(w, r, u, parts[1:])
		return
	case "meta":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can edit descriptions"))
			return
		}
		if arg(2) == "artwork" {
			s.titleArtworkAPI(w, r, arg(1))
			return
		}
		what, name := editTold(r.Method, arg(2)), ""
		if what != "" {
			name = s.nameOf(arg(1))
		}
		told(w, func(w http.ResponseWriter) { s.metaAPI(w, r, arg(1), arg(2)) }, func() {
			if what != "" {
				s.log("%s %s %s", u.Name, what, name)
			}
		})
		return
	case "artwork":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can fetch artwork"))
			return
		}
		s.artworkAPI(w, r)
		return
	case "screens":
		s.screens.api(w, r, u, arg(1), strings.Join(parts[min(2, len(parts)):], "/"))
		return
	case "settings":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can change the settings"))
			return
		}
		if arg(1) == "folders" {
			s.foldersAPI(w, r)
		} else {
			told(w, func(w http.ResponseWriter) { s.settingsAPI(w, r) }, func() {
				if r.Method == http.MethodPost {
					s.log("(the settings were changed by %s)", u.Name)
				}
			})
		}
		return
	case "users":
		if !u.Admin {
			apiError(w, http.StatusForbidden, errors.New("only an administrator can manage users"))
			return
		}
		if arg(2) == "sessions" {
			s.signOutAPI(w, r, u, arg(1))
			return
		}
		s.usersAPI(w, r, u, arg(1))
		return
	case "sessions":
		s.sessionsAPI(w, r, u, arg(1))
		return
	}

	cat, err := s.lib.Catalog()
	if err != nil {
		apiError(w, http.StatusInternalServerError, err)
		return
	}
	switch parts[0] {
	case "mine":
		s.mineAPI(w, r, cat, u, arg(1))
		return
	case "history":
		s.historyAPI(w, r, cat, u, arg(1))
		return
	}
	switch parts[0] {
	case "library":
		writeJSON(w, http.StatusOK, s.libraryJSON(cat, u))
	case "image":
		if file := s.imagePath(cat, arg(1), arg(2)); file != "" {
			w.Header().Set("Cache-Control", "private, max-age=3600")
			http.ServeFile(w, r, file)
		} else {
			http.NotFound(w, r)
		}
	case "item", "stream", "transcode", "subs", "progress", "link":
		it := cat.items[arg(1)]
		if it == nil {
			apiError(w, http.StatusNotFound, errNotFound)
			return
		}
		switch parts[0] {
		case "item":
			writeJSON(w, http.StatusOK, s.itemJSON(it, u, true))
		case "stream":
			s.serveVideo(w, r, it, u.Name)
		case "transcode":
			s.transcode(w, r, it, u)
		case "link":
			s.linkAPI(w, r, it, u)
		case "subs":
			offset, _ := strconv.ParseFloat(r.URL.Query().Get("offset"), 64)
			s.serveSubtitle(w, r, it, strings.TrimSuffix(arg(2), ".vtt"), offset)
		case "progress":
			var req struct {
				Position float64 `json:"position"`
				Played   *bool   `json:"played"`
			}
			if err := readJSON(r, &req); err != nil {
				apiError(w, http.StatusBadRequest, err)
				return
			}
			if u.Guest {
				// Nothing is remembered for somebody without an account.
			} else if req.Played != nil { // marked by hand
				s.auth.Update(u.ID, it.ID, func(p *Progress) { p.Played, p.Position = *req.Played, 0 })
				s.log("%s marked %s as %s", u.Name, titleOf(it), map[bool]string{true: "watched", false: "not watched"}[*req.Played])
			} else {
				before := s.auth.Progress(u.ID, it.ID)
				after := s.auth.Watch(u.ID, viewing(it), req.Position, s.lib.Duration(it).Seconds())
				s.watched(u, it, before, after, req.Position, s.lib.Duration(it).Seconds(), r.URL.Query().Get("stopped") != "")
			}
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	default:
		apiError(w, http.StatusNotFound, errNotFound)
	}
}

// browserName says which browser signed in, for the list of devices:
// "Safari on iPhone".
func browserName(agent string) string {
	find := func(names [][2]string) string {
		for _, n := range names {
			if strings.Contains(agent, n[0]) {
				return n[1]
			}
		}
		return ""
	}
	// In this order: most browsers claim to be the ones further down, too.
	browser := find([][2]string{{"Edg", "Edge"}, {"OPR/", "Opera"}, {"YaBrowser", "Yandex Browser"}, {"SamsungBrowser", "Samsung Internet"},
		{"Firefox", "Firefox"}, {"FxiOS", "Firefox"}, {"CriOS", "Chrome"}, {"Chrome", "Chrome"}, {"Safari", "Safari"}})
	system := find([][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Windows", "Windows"},
		{"Macintosh", "Mac"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"}})
	switch {
	case browser == "":
		return "Web browser"
	case system == "":
		return browser
	}
	return browser + " on " + system
}

// sessionsAPI serves /api/sessions: where the user is signed in (GET), and
// signing out there: DELETE with an ID, or without one everywhere but here.
func (s *Server) sessionsAPI(w http.ResponseWriter, r *http.Request, u *User, id string) {
	if u.Guest {
		apiError(w, http.StatusForbidden, errors.New("sign in first"))
		return
	}
	switch {
	case r.Method == http.MethodGet && id == "":
		list := []map[string]any{}
		for _, d := range s.auth.Devices(u.ID, s.token(r)) {
			name := d.Name
			if name == "" || name == "web" { // as earlier versions called every browser
				name = "Web browser"
			}
			entry := map[string]any{"id": d.ID, "name": name, "created": d.Created.Unix()}
			if !d.Used.IsZero() {
				entry["used"] = d.Used.Unix()
			}
			if d.Current {
				entry["current"] = true
			}
			list = append(list, entry)
		}
		writeJSON(w, http.StatusOK, list)
	case r.Method == http.MethodDelete && id == "":
		s.auth.EndSessions(u.ID, s.token(r))
		s.log("%s signed out on all other devices", u.Name)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case r.Method == http.MethodDelete:
		name, ok := s.auth.EndDevice(u.ID, id)
		if !ok {
			apiError(w, http.StatusNotFound, errors.New("this device is signed out already"))
			return
		}
		s.log("%s signed out on another device (%s)", u.Name, name)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// signOutAPI serves DELETE /api/users/{id}/sessions: an administrator signs
// a user out everywhere (themselves: everywhere but here).
func (s *Server) signOutAPI(w http.ResponseWriter, r *http.Request, me *User, id string) {
	if r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	for _, u := range s.auth.List() {
		if u.ID == id {
			s.auth.EndSessions(id, s.token(r))
			s.log("%s signed %s out on all devices", me.Name, u.Name)
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
	}
	apiError(w, http.StatusNotFound, errors.New("no such user"))
}

func (s *Server) usersAPI(w http.ResponseWriter, r *http.Request, me *User, id string) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.auth.List())
	case http.MethodPost:
		var req struct {
			Name, Password string
			Admin          bool
		}
		if err := readJSON(r, &req); err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if strings.EqualFold(req.Name, me.Name) && !req.Admin {
			apiError(w, http.StatusBadRequest, errors.New("you cannot take the administrator role from yourself"))
			return
		}
		existed := false
		for _, other := range s.auth.List() {
			existed = existed || strings.EqualFold(other.Name, req.Name)
		}
		if req.Password != "" && len(req.Password) < minPassword {
			apiError(w, http.StatusBadRequest, errShortPassword)
			return
		}
		u, err := s.auth.SetUser(req.Name, req.Password, req.Admin)
		if err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		if existed && req.Password != "" {
			// Whoever knew the old password is signed out everywhere; the
			// administrator changing their own stays signed in here.
			s.auth.EndSessions(u.ID, s.token(r))
		}
		role := map[bool]string{true: "administrator", false: "viewer"}[u.Admin]
		switch {
		case !existed:
			s.log("%s added the user %s (%s)", me.Name, u.Name, role)
		case req.Password != "":
			s.log("%s changed the password of %s", me.Name, u.Name)
		default:
			s.log("%s made %s %s", me.Name, u.Name, map[bool]string{true: "an administrator", false: "a viewer"}[u.Admin])
		}
		writeJSON(w, http.StatusOK, userJSON(u))
	case http.MethodDelete:
		if id == me.ID {
			apiError(w, http.StatusBadRequest, errors.New("you cannot delete yourself"))
			return
		}
		name := id
		for _, other := range s.auth.List() {
			if other.ID == id {
				name = other.Name
			}
		}
		if err := s.auth.DeleteUser(id); err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		s.log("%s deleted the user %s", me.Name, name)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// itemJSON describes a video for the web interface; with details it adds
// what the player needs.
func (s *Server) itemJSON(it *CatItem, u *User, details bool) map[string]any {
	p := s.auth.Progress(u.ID, it.ID)
	m := map[string]any{
		"id": it.ID, "kind": it.Kind, "title": it.Title, "localTitle": it.LocalTitle, "year": it.Year,
		"duration": s.lib.Duration(it).Seconds(), "position": p.Position, "played": p.Played,
		"added": it.ModTime.Unix(), "rating": it.Rating, "genres": it.Genres,
	}
	mineJSON(m, p)
	if it.Kind == kindEpisode {
		m["episode"], m["episodeEnd"], m["season"] = it.Episode, it.EpisodeEnd, it.Season.Number
		m["show"], m["showId"] = it.Show.Title, it.Show.ID
		// The version of its still, so that a new one is not taken from
		// the browser's cache; "" while there is none.
		m["thumb"] = ""
		if still := s.episodeStill(it); still != "" {
			if st, err := os.Stat(still); err == nil {
				m["thumb"] = strconv.FormatInt(st.ModTime().Unix(), 36)
			}
		}
	} else {
		m["poster"], m["backdrop"] = it.Poster != "", it.Backdrop != ""
	}
	if all := it.all(); len(all) > 1 {
		if !details {
			m["versions"] = len(all)
		} else {
			labels, list := s.versionLabels(it), make([]map[string]any, len(all))
			for i, v := range all {
				list[i] = map[string]any{"id": v.ID, "label": labels[i], "size": v.Size, "file": filepath.Base(v.Path)}
			}
			m["versions"] = list
		}
	}
	if !details {
		return m
	}
	m["plot"], m["originalTitle"], m["tagline"], m["date"] = it.Plot, it.OriginalTitle, it.Tagline, it.Date
	m["imdb"], m["size"], m["file"] = it.IMDb, it.Size, it.Rel
	if len(s.libRoots()) > 1 { // which of the library folders
		m["file"] = filepath.Join(filepath.Base(it.Root), it.Rel)
	}
	info := s.lib.Probe(it)
	var audio []map[string]any
	for _, st := range info.Streams {
		if st.Type == "audio" {
			audio = append(audio, map[string]any{"language": st.Language, "title": st.Title, "codec": st.Codec, "channels": st.Channels})
		}
	}
	m["audio"], m["subtitleTracks"] = audio, s.subtitleTracks(it)
	if v := info.stream("video"); v != nil {
		m["video"] = fmt.Sprintf("%s %dx%d", v.Codec, v.Width, v.Height)
	}
	m["canTranscode"] = s.ffmpeg != ""
	// With the tracks known, the player is told whether the browser can
	// take the file as it is; unknown is left for the browser to try.
	if v, a := info.stream("video"), info.stream("audio"); v != nil {
		m["direct"] = browserContainers[strings.ToLower(filepath.Ext(it.Path))] && browserVideo[v.Codec] &&
			!strings.Contains(v.Profile, "10") && !v.Interlaced() && (a == nil || browserAudio[a.Codec])
	}
	return m
}

func (s *Server) libraryJSON(cat *Catalog, u *User) map[string]any {
	people := func(cast []Person) []map[string]string {
		out := make([]map[string]string, 0, len(cast))
		for _, p := range cast {
			out = append(out, map[string]string{"name": p.Name, "role": p.Role})
		}
		return out
	}
	movies := make([]map[string]any, 0, len(cat.Movies))
	for _, it := range cat.Movies {
		m := s.itemJSON(it, u, false)
		m["plot"], m["tagline"], m["originalTitle"], m["mpaa"], m["date"] = it.Plot, it.Tagline, it.OriginalTitle, it.MPAA, it.Date
		m["countries"], m["studios"], m["directors"], m["writers"] = it.Countries, it.Studios, it.Directors, it.Writers
		m["cast"], m["imdb"] = people(it.Cast), it.IMDb
		if it.Collection != "" {
			m["collection"] = it.Collection
		}
		movies = append(movies, m)
	}
	shows := make([]map[string]any, 0, len(cat.Shows))
	for _, show := range cat.Shows {
		seasons := make([]map[string]any, 0, len(show.Seasons))
		for _, season := range show.Seasons {
			episodes := make([]map[string]any, 0, len(season.Episodes))
			for _, ep := range season.Episodes {
				e := s.itemJSON(ep, u, false)
				e["plot"], e["date"] = ep.Plot, ep.Date
				episodes = append(episodes, e)
			}
			seasons = append(seasons, map[string]any{"id": season.ID, "number": season.Number, "poster": season.Poster != "", "episodes": episodes})
		}
		shows = append(shows, map[string]any{
			"id": show.ID, "title": show.Title, "localTitle": show.LocalTitle, "year": show.Year, "plot": show.Plot,
			"genres": show.Genres, "rating": show.Rating, "poster": show.Poster != "", "backdrop": show.Backdrop != "",
			"added": show.ModTime.Unix(), "seasons": seasons,
			"originalTitle": show.OriginalTitle, "mpaa": show.MPAA, "date": show.Date, "status": show.Status,
			"studios": show.Studios, "cast": people(show.Cast), "imdb": show.IMDb,
		})
		mineJSON(shows[len(shows)-1], s.auth.Progress(u.ID, show.ID))
	}
	return map[string]any{"name": s.serverName(), "movies": movies, "shows": shows, "folders": len(s.libRoots())}
}

// What current browsers play without help. Matroska is on the list because
// Chrome and Firefox open it when the tracks inside are these.
var (
	browserContainers = map[string]bool{".mp4": true, ".m4v": true, ".mov": true, ".webm": true, ".mkv": true}
	browserVideo      = map[string]bool{"h264": true, "vp8": true, "vp9": true, "av1": true}
	browserAudio      = map[string]bool{"aac": true, "mp3": true, "opus": true, "vorbis": true, "flac": true}
)

// transcode streams a video in a form browsers play: MP4 with H.264 and
// AAC. A track that already is what browsers accept is copied, which costs
// almost nothing; anything else is re-encoded on the fly. The stream
// cannot be seeked, so the player asks for a new one from another start;
// the viewer's earlier stream is ended first, which is what a seek is.
func (s *Server) transcode(w http.ResponseWriter, r *http.Request, it *CatItem, u *User) {
	if s.ffmpeg == "" {
		apiError(w, http.StatusNotImplemented, errors.New("ffmpeg is not installed on the server"))
		return
	}
	ctx, done := s.conversions.begin(r.Context(), u.ID)
	defer done()
	if !s.takeSlot(ctx) {
		if ctx.Err() == nil {
			apiError(w, http.StatusServiceUnavailable, errBusyConverting)
		}
		return
	}
	defer func() { <-s.transcodes }()
	who := u.Name
	q := r.URL.Query()
	start, _ := strconv.ParseFloat(q.Get("start"), 64)
	audio, _ := strconv.Atoi(q.Get("audio"))
	burn := -1 // a picture subtitle track to burn in
	if q.Get("burn") != "" {
		burn, _ = strconv.Atoi(q.Get("burn"))
	}

	conv := s.convertArgs(it, convertOptions{audio: audio, burn: burn})
	args := append([]string{"-nostdin", "-v", "error"}, conv.input...)
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start, 'f', 3, 64))
	}
	args = append(args, "-i", it.Path)
	args = append(args, conv.output...)
	args = append(args, "-f", "mp4", "-movflags", "frag_keyframe+empty_moov+default_base_moof", "pipe:1")

	var stderr bytes.Buffer
	out := &countingWriter{w: w}
	cmd := exec.CommandContext(ctx, s.ffmpeg, args...) // killed when the viewer leaves or seeks
	cmd.Stdout, cmd.Stderr = out, &stderr
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	s.log("▶ %s (%s)  %s  [converted, from %s]", who, clientIP(r), it.Title, time.Duration(start)*time.Second)
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		s.log("ffmpeg: %v: %s", err, lastLine(stderr.String()))
		if conv.hw != "" && out.n < 64<<10 { // failed at the start: the player's next try goes to the processor
			s.hwGaveUp(it.Path, lastLine(stderr.String()))
		}
	}
}

// countingWriter counts what passes through.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

var reSRTTime = regexp.MustCompile(`(\d+):(\d\d):(\d\d)[,.](\d\d\d)`)

// subtitleText reads a subtitle file as UTF-8. Old Russian subtitles are
// usually in Windows-1251.
func subtitleText(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if len(data) >= 2 && (data[0] == 0xFF && data[1] == 0xFE || data[0] == 0xFE && data[1] == 0xFF) {
		return utf16Text(data), nil
	}
	if utf8.Valid(data) {
		return string(data), nil
	}
	var b strings.Builder
	for _, c := range data {
		switch {
		case c < 0x80:
			b.WriteByte(c)
		case c >= 0xC0:
			b.WriteRune(rune(c) - 0xC0 + 'А')
		default:
			b.WriteRune(cp1251[c-0x80])
		}
	}
	return b.String(), nil
}

// cp1251 holds the characters 0x80–0xBF of Windows-1251: quotes, dashes and
// the letters of other Cyrillic alphabets. (0x98 stands for nothing.)
var cp1251 = []rune("ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\uFFFD™љ›њќћџ" +
	"\u00A0ЎўЈ¤Ґ¦§Ё©Є«¬\u00AD®Ї°±Ііґµ¶·ё№є»јЅѕї")

// utf16Text decodes UTF-16 that starts with a byte order mark, as Windows
// programs save "Unicode" text.
func utf16Text(data []byte) string {
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 0xFE {
		order = binary.BigEndian
	}
	units := make([]uint16, 0, len(data)/2)
	for data = data[2:]; len(data) >= 2; data = data[2:] {
		units = append(units, order.Uint16(data))
	}
	return string(utf16.Decode(units))
}

// subtitles serves an .srt file as WebVTT, the format browsers accept. The
// cues are shifted back by offset seconds: a converted stream that starts
// in the middle of the film counts its time from zero.
