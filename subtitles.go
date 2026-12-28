package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Subtitles of a video: the tracks inside the file and the text files next
// to it (.srt, .ass, .ssa, .vtt). Text tracks are given to players as WebVTT; the tracks inside the
// file are taken out by ffmpeg once — all of them in one reading of the
// file — and kept in the cache. Picture tracks (Blu-ray PGS, DVD) cannot be
// shown by browsers or Apple's players over the video: they are burned into
// the picture of a converted stream.

// imageSubtitles are the picture subtitle codecs, with Jellyfin's names.
var imageSubtitles = map[string]string{
	"hdmv_pgs_subtitle": "pgssub", "dvd_subtitle": "dvdsub", "dvb_subtitle": "dvbsub", "xsub": "xsub",
}

// subtitleTrack is a subtitle track as the web player lists it.
type subtitleTrack struct {
	Key     string `json:"key"` // "e3": stream 3 of the file; "x0": the first subtitle file next to it
	Label   string `json:"label"`
	Lang    string `json:"lang,omitempty"`
	Image   bool   `json:"image,omitempty"` // pictures: only burned into a converted stream
	Default bool   `json:"default,omitempty"`
	Forced  bool   `json:"forced,omitempty"`
	Ordinal int    `json:"ordinal"` // among the file's subtitle tracks: what to burn in (ffmpeg's 0:s:N)
	stream  int
}

var languageNames = map[string]string{
	"eng": "English", "en": "English", "rus": "Russian", "ru": "Russian", "ukr": "Ukrainian", "uk": "Ukrainian",
	"fre": "French", "fra": "French", "fr": "French", "ger": "German", "deu": "German", "de": "German",
	"spa": "Spanish", "es": "Spanish", "ita": "Italian", "it": "Italian", "por": "Portuguese", "pt": "Portuguese",
	"dut": "Dutch", "nld": "Dutch", "nl": "Dutch", "swe": "Swedish", "sv": "Swedish", "nob": "Norwegian",
	"nor": "Norwegian", "no": "Norwegian", "dan": "Danish", "da": "Danish", "fin": "Finnish", "fi": "Finnish",
	"pol": "Polish", "pl": "Polish", "cze": "Czech", "ces": "Czech", "cs": "Czech", "jpn": "Japanese", "ja": "Japanese",
	"chi": "Chinese", "zho": "Chinese", "zh": "Chinese", "kor": "Korean", "ko": "Korean", "tur": "Turkish", "tr": "Turkish",
	"heb": "Hebrew", "he": "Hebrew", "ara": "Arabic", "ar": "Arabic", "gre": "Greek", "ell": "Greek", "el": "Greek",
	"hun": "Hungarian", "hu": "Hungarian", "rum": "Romanian", "ron": "Romanian", "ro": "Romanian", "bul": "Bulgarian",
}

func languageName(code string) string {
	if name, ok := languageNames[strings.ToLower(code)]; ok {
		return name
	}
	return code
}

// subtitleTracks lists the subtitles a player can offer: text tracks of the
// file, picture tracks of the file, and subtitle files next to it.
func (s *Server) subtitleTracks(it *CatItem) []subtitleTrack {
	var out []subtitleTrack
	ordinal := 0
	for _, st := range s.lib.Probe(it).Streams {
		if st.Type != "subtitle" {
			continue
		}
		n := ordinal
		ordinal++
		_, image := imageSubtitles[st.Codec]
		if !image && !jfTextSubtitles[st.Codec] {
			continue // neither text nor a known kind of picture
		}
		label := firstNonEmpty(st.Title, languageName(st.Language), fmt.Sprintf("Track %d", n+1))
		if st.Title != "" && st.Language != "" && !strings.Contains(strings.ToLower(st.Title), strings.ToLower(languageName(st.Language))) {
			label = languageName(st.Language) + " — " + st.Title
		}
		if st.Forced {
			label += " (forced)"
		}
		out = append(out, subtitleTrack{Key: fmt.Sprintf("e%d", st.Index), Label: label, Lang: st.Language,
			Image: image, Default: st.Default, Forced: st.Forced, Ordinal: n, stream: st.Index})
	}
	stem := strings.TrimSuffix(filepath.Base(it.Path), filepath.Ext(it.Path))
	for i, path := range it.Subs {
		// "Film.en.srt", "Film.forced.ru.srt": what is between the names.
		extra := strings.Trim(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), stem), filepath.Ext(path)), ".")
		label := "External"
		lang := ""
		if extra != "" {
			parts := strings.Split(extra, ".")
			lang = parts[len(parts)-1]
			label = languageName(lang) + " (file)"
		}
		if subtitleOrder(path) > 1 { // often the same text as an .srt beside it
			label += " " + strings.ToUpper(strings.TrimPrefix(filepath.Ext(path), "."))
		}
		out = append(out, subtitleTrack{Key: fmt.Sprintf("x%d", i), Label: label, Lang: lang, Ordinal: -1, stream: -1})
	}
	return out
}

// subtitleOrder is the place of a subtitle file among those of a video, by
// its format; 0 for what is not text or not known. The .srt files come
// first: apps refer to the files by number, and only those were listed
// before.
func subtitleOrder(path string) int {
	return map[string]int{".srt": 1, ".ass": 2, ".ssa": 3, ".vtt": 4}[strings.ToLower(filepath.Ext(path))]
}

// subtitleSRT is the text of a text track as SRT: a file next to the video,
// or a track of the file taken out by ffmpeg.
func (s *Server) subtitleSRT(it *CatItem, key string) (string, error) {
	switch {
	case strings.HasPrefix(key, "x") || isNumber(key): // ("3": an .srt, as earlier versions numbered them)
		n, _ := strconv.Atoi(strings.TrimPrefix(key, "x"))
		if n < 0 || n >= len(it.Subs) {
			return "", errNotFound
		}
		text, err := subtitleText(it.Subs[n])
		if err != nil {
			return "", err
		}
		switch subtitleOrder(it.Subs[n]) {
		case 2, 3:
			text = assToSRT(text)
		case 4:
			text = vttToSRT(text)
		}
		return text, nil
	case strings.HasPrefix(key, "e"):
		stream, err := strconv.Atoi(key[1:])
		if err != nil {
			return "", errNotFound
		}
		return s.embeddedSubtitle(it, stream)
	}
	return "", errNotFound
}

// subtitleCache takes the text tracks out of files, one file at a time.
type subtitleCache struct {
	mu      sync.Mutex
	working map[string]chan struct{} // files being read
}

// embeddedSubtitle is a text track of the file as SRT. Taking tracks out
// reads the whole file, so all its text tracks are taken at once and kept
// in the cache, under a name that changes with the file.
func (s *Server) embeddedSubtitle(it *CatItem, stream int) (string, error) {
	tracks := map[int]bool{}
	for _, st := range s.lib.ProbeNow(it).Streams {
		if st.Type == "subtitle" && jfTextSubtitles[st.Codec] {
			tracks[st.Index] = true
		}
	}
	if !tracks[stream] {
		return "", errNotFound
	}
	sum := md5.Sum([]byte(fmt.Sprintf("%s|%d|%d", it.Path, it.Size, it.ModTime.UnixNano())))
	dir := filepath.Join(s.cacheRoot(), "subtitles", hex.EncodeToString(sum[:8]))
	file := filepath.Join(dir, fmt.Sprintf("%d.srt", stream))
	if data, err := os.ReadFile(file); err == nil {
		return string(data), nil
	}
	if s.ffmpeg == "" {
		return "", errors.New("ffmpeg is not installed on the server")
	}

	c := &s.subs
	c.mu.Lock()
	if c.working == nil {
		c.working = map[string]chan struct{}{}
	}
	if wait, busy := c.working[dir]; busy { // somebody is taking them out already
		c.mu.Unlock()
		<-wait
		data, err := os.ReadFile(file)
		return string(data), err
	}
	done := make(chan struct{})
	c.working[dir] = done
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.working, dir)
		c.mu.Unlock()
		close(done)
	}()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	args := []string{"-nostdin", "-v", "error", "-y", "-i", it.Path}
	for index := range tracks {
		args = append(args, "-map", fmt.Sprintf("0:%d", index), "-c:s", "srt", "-f", "srt", filepath.Join(dir, fmt.Sprintf("%d.srt.tmp", index)))
	}
	var stderr bytes.Buffer
	cmd := exec.Command(s.ffmpeg, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("the subtitles could not be taken out: %s", lastLine(stderr.String()))
	}
	for index := range tracks {
		tmp := filepath.Join(dir, fmt.Sprintf("%d.srt.tmp", index))
		os.Rename(tmp, strings.TrimSuffix(tmp, ".tmp"))
	}
	data, err := os.ReadFile(file)
	return string(data), err
}

// serveSubtitle answers with a text track as WebVTT, its times moved back by
// offset seconds: a converted stream that starts later starts at zero.
func (s *Server) serveSubtitle(w http.ResponseWriter, r *http.Request, it *CatItem, key string, offset float64) {
	text, err := s.subtitleSRT(it, key)
	if err == errNotFound {
		http.NotFound(w, r)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	io.WriteString(w, srtToVTT(text, offset))
}

var (
	reASSTags = regexp.MustCompile(`\{[^}]*\}`)
	reDrawing = regexp.MustCompile(`\\p(\d+)`)
	reASSTime = regexp.MustCompile(`^(\d+):(\d+):(\d+)[.:](\d{1,3})$`)
	reVTTTime = regexp.MustCompile(`^(?:(\d+):)?(\d{1,2}):(\d{2})\.(\d{3})\s+-->\s+(?:(\d+):)?(\d{1,2}):(\d{2})\.(\d{3})`)
	reVTTTags = regexp.MustCompile(`</?(?:c|v|lang|ruby|rt)(?:[ .][^>]*)?>|<\d[\d:.]*>`)
)

// cue is a subtitle: when it shows (in ms) and its text.
type cue struct {
	from, to int
	text     string
}

func cuesToSRT(cues []cue) string {
	stamp := func(ms int) string {
		return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	}
	var b strings.Builder
	for i, c := range cues {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, stamp(c.from), stamp(c.to), c.text)
	}
	return b.String()
}

// assToSRT takes the lines out of an .ass or .ssa file. Places, fonts and
// colours are lost; drawings (signs made of vector pictures) are left out.
func assToSRT(text string) string {
	start, end, body := 1, 2, 9 // where the fields are, unless the file says otherwise
	fields := 10
	events := false
	var cues []cue
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			events = strings.EqualFold(line, "[Events]")
			continue
		}
		kind, rest, _ := strings.Cut(line, ":")
		if !events {
			continue
		}
		if strings.EqualFold(kind, "Format") {
			names := strings.Split(rest, ",")
			fields = len(names)
			for i, name := range names {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "start":
					start = i
				case "end":
					end = i
				case "text":
					body = i
				}
			}
			continue
		}
		if !strings.EqualFold(kind, "Dialogue") {
			continue
		}
		parts := strings.SplitN(rest, ",", fields) // the text is last, and may hold commas
		if len(parts) <= max(start, end, body) {
			continue
		}
		from, ok1 := assTime(parts[start])
		to, ok2 := assTime(parts[end])
		said := assLine(parts[body])
		if ok1 && ok2 && to > from && said != "" {
			cues = append(cues, cue{from, to, said})
		}
	}
	sort.SliceStable(cues, func(a, b int) bool { return cues[a].from < cues[b].from })
	// A line with a shadow or an outline of its own is written several times.
	shown := cues[:0]
	for _, c := range cues {
		if n := len(shown); n == 0 || shown[n-1] != c {
			shown = append(shown, c)
		}
	}
	return cuesToSRT(shown)
}

func assTime(s string) (ms int, ok bool) {
	m := reASSTime.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	part := atoi((m[4] + "00")[:3])
	return (atoi(m[1])*3600+atoi(m[2])*60+atoi(m[3]))*1000 + part, true
}

// assLine is what a line says, without the codes in braces.
func assLine(s string) string {
	var b strings.Builder
	drawing := false
	rest := s
	for rest != "" {
		at := reASSTags.FindStringIndex(rest)
		said := rest
		if at != nil {
			said = rest[:at[0]]
		}
		if !drawing {
			b.WriteString(said)
		}
		if at == nil {
			break
		}
		for _, m := range reDrawing.FindAllStringSubmatch(rest[at[0]:at[1]], -1) {
			drawing = m[1] != "0"
		}
		rest = rest[at[1]:]
	}
	said := strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ").Replace(b.String())
	var lines []string
	for _, line := range strings.Split(said, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line) // an empty line would end the subtitle
		}
	}
	return strings.Join(lines, "\n")
}

// vttToSRT takes the subtitles out of a .vtt file.
func vttToSRT(text string) string {
	var cues []cue
	ms := func(h, m, s, f string) int { return (atoi(h)*3600+atoi(m)*60+atoi(s))*1000 + atoi(f) }
	for _, block := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		lines := strings.Split(strings.Trim(block, "\n"), "\n")
		for i, line := range lines { // the name of the subtitle may come before its times
			m := reVTTTime.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				continue
			}
			said := strings.TrimSpace(html.UnescapeString(reVTTTags.ReplaceAllString(strings.Join(lines[i+1:], "\n"), "")))
			if said != "" {
				cues = append(cues, cue{ms(m[1], m[2], m[3], m[4]), ms(m[5], m[6], m[7], m[8]), said})
			}
			break
		}
	}
	return cuesToSRT(cues)
}

// srtToVTT turns SRT into WebVTT, shifting the times.
func srtToVTT(text string, offset float64) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = reSRTTime.ReplaceAllStringFunc(text, func(m string) string {
		p := reSRTTime.FindStringSubmatch(m)
		ms := (atoi(p[1])*3600+atoi(p[2])*60+atoi(p[3]))*1000 + atoi(p[4]) - int(offset*1000)
		ms = max(ms, 0)
		return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
	})
	return "WEBVTT\n\n" + text
}
