package main

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The colours of HDR land where an ordinary screen shows them.
func TestHDRTable(t *testing.T) {
	for _, nits := range []float64{0.1, 1, 100, 1000, 10000} {
		if got := pqInverse(pq(nits)); math.Abs(got-nits) > nits/1000 {
			t.Errorf("PQ there and back: %v becomes %v", nits, got)
		}
	}
	if v := pq(100); math.Abs(v-0.508) > 0.001 { // as the standard's tables have it
		t.Errorf("PQ of 100 cd/m²: %v", v)
	}
	if r, g, b := hlgLight(1, 1, 1); math.Abs(r-hdrPeak) > 1 || r != g && math.Abs(g-b) > 1 {
		t.Errorf("the brightest HLG: %v %v %v cd/m²", r, g, b)
	}
	last := -1.0
	for i := 0; i <= 100; i++ { // brighter stays brighter, grey stays grey
		v := float64(i) / 100
		for _, kind := range []string{"HDR10", "HLG"} {
			r, g, b := toSDR(kind, v, v, v)
			if math.Abs(r-g) > 0.002 || math.Abs(g-b) > 0.002 {
				t.Errorf("%s grey %v is coloured: %v %v %v", kind, v, r, g, b)
			}
			if kind == "HDR10" {
				if r < last-1e-9 {
					t.Errorf("%v is darker than what is less bright: %v after %v", v, r, last)
				}
				last = r
			}
		}
	}
	white, _, _ := toSDR("HDR10", pq(203), pq(203), pq(203)) // the white of a page or a shirt
	if dark, _, _ := toSDR("HDR10", 0, 0, 0); dark != 0 || white < 0.85 || white > 0.99 {
		t.Errorf("black %v, white %v", dark, white)
	}
}

// HDR is converted to SDR: the colours come out as they were meant.
func TestHDRConversion(t *testing.T) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := filepath.Join(t.TempDir(), "it's, [a] folder: 100%; ok") // as a filter's option
	os.MkdirAll(dir, 0o755)
	// A red of 203 cd/m² in BT.2020, as an HDR10 film has it.
	y, cb, cr := 0.0, 0.0, 0.0
	{
		r, g, b := pq(0.6274*203), pq(0.0691*203), pq(0.0164*203) // BT.709 red
		y = 0.2627*r + 0.6780*g + 0.0593*b
		cb, cr = (b-y)/1.8814, (r-y)/1.4746
	}
	film := filepath.Join(dir, "red.mkv")
	// The frames themselves say what their colours are: ffmpeg 8 goes by them,
	// not by the options of the encoder.
	source := fmt.Sprintf("color=black:s=320x180:r=10:d=1,format=yuv420p10le,geq=lum=%d:cb=%d:cr=%d,"+
		"setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
		int(64+876*y+0.5), int(512+896*cb+0.5), int(512+896*cr+0.5))
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", source, "-c:v", "libx264", "-qp", "4", // x265 is not in every build
		"-color_trc", "smpte2084", "-color_primaries", "bt2020", "-colorspace", "bt2020nc", film).CombinedOutput(); err != nil {
		t.Skipf("this ffmpeg makes no 10-bit video: %v %s", err, out)
	}
	p := &prober{tool: ffprobe, known: map[string]probeInfo{}, queued: map[string]bool{}}
	s := &Server{lib: NewLibrary(nil, p), prober: p, ffmpeg: ffmpeg, log: func(string, ...any) {}}
	s.live.cacheDir = dir
	it := &CatItem{Path: film}
	if v := s.lib.ProbeNow(it).stream("video"); v == nil || v.HDR() != "HDR10" || v.bits() != 10 {
		t.Fatalf("the film is not seen as HDR: %+v", v)
	}
	conv := s.convertArgs(it, convertOptions{burn: -1})
	out := filepath.Join(dir, "out.mp4")
	args := append(append([]string{"-v", "error", "-i", film}, conv.output...), "-y", out)
	if msg, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s\n%v", err, msg, args)
	}
	if v := p.probe(out).stream("video"); v == nil || v.Codec != "h264" || v.HDR() != "" || v.Space != "bt709" || v.bits() != 8 {
		t.Errorf("converted: %+v", v)
	}
	pixel, err := exec.Command(ffmpeg, "-v", "error", "-i", out, "-frames:v", "1",
		"-vf", "crop=2:2:100:100,scale=in_color_matrix=bt709:in_range=tv,format=rgb24", "-f", "rawvideo", "-").Output()
	if err != nil || len(pixel) < 3 {
		t.Fatalf("%v, %d bytes", err, len(pixel))
	}
	if r, g, b := pixel[0], pixel[1], pixel[2]; r < 200 || g > 50 || b > 50 {
		t.Errorf("red became %d %d %d", r, g, b)
	}

	// On a graphics card the processor changes the colours, before the card
	// encodes; with subtitles too.
	for _, method := range hwMethods {
		s.live.hw = &hwAccel{method: method, device: "/dev/dri/renderD128"}
		for _, burn := range []int{-1, 0} {
			conv := s.convertArgs(it, convertOptions{burn: burn})
			joined := strings.Join(append(conv.input, conv.output...), " ")
			lut, upload := strings.Index(joined, "lut3d="), strings.Index(joined, "hwupload")
			if lut < 0 || upload < lut || strings.Contains(joined, "-hwaccel ") {
				t.Errorf("%s, subtitles %d: %s", method, burn, joined)
			}
		}
	}
}

// A connection's limit: a file above it is made smaller, one below is not.
func TestBitrateLimit(t *testing.T) {
	p := &prober{known: map[string]probeInfo{}, queued: map[string]bool{}}
	s := &Server{lib: NewLibrary(nil, p), prober: p, log: func(string, ...any) {}}
	it := &CatItem{Path: "/films/x.mkv"}
	p.known[probeJob{it.Path, it.Size, it.ModTime}.key()] = probeInfo{Bitrate: 10_000_000, Streams: []streamInfo{
		{Type: "video", Codec: "h264", Profile: "High", FieldOrder: "progressive"}}}
	args := func(o convertOptions) (conversion, string) {
		o.burn = -1
		c := s.convertArgs(it, o)
		return c, strings.Join(c.output, " ")
	}
	for _, limit := range []int{0, 10_000_000, 50_000_000} {
		if c, got := args(convertOptions{maxRate: limit}); !c.copied {
			t.Errorf("limit %d: %s", limit, got)
		}
	}
	if c, got := args(convertOptions{maxRate: 3_000_000}); c.copied || !strings.Contains(got, "-maxrate 2808000 ") || !strings.Contains(got, "min(1280,iw)") {
		t.Errorf("limit of 3 Mbit/s: %s", got)
	}
	if c, _ := args(convertOptions{encode: true}); c.copied {
		t.Error("a track the player does not take is copied")
	}
	for _, method := range hwMethods {
		s.live.hw = &hwAccel{method: method, device: "x"}
		if _, got := args(convertOptions{maxRate: 3_000_000}); !strings.Contains(got, "-maxrate 2808000") || strings.Contains(got, "-qp") || strings.Contains(got, "-cq") {
			t.Errorf("%s: %s", method, got)
		}
	}
}

// What a player says it takes of a codec decides whether a file is played
// as it is.
func TestCodecProfiles(t *testing.T) {
	film := probeInfo{Streams: []streamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", Level: 51, Width: 3840, Height: 2160, PixelFormat: "yuv420p", FrameRate: 23.976},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 6, Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Channels: 2},
	}}
	level := jfCondition{"LessThanEqual", "VideoLevel", "41", false}
	for name, c := range map[string]struct {
		profile jfCodecProfile
		audio   int
		broken  bool
	}{
		"a level too high":                {jfCodecProfile{Type: "Video", Codec: "h264", Conditions: []jfCondition{level}}, 1, true},
		"a level that is enough":          {jfCodecProfile{Type: "Video", Codec: "h264", Conditions: []jfCondition{{"LessThanEqual", "VideoLevel", "52", true}}}, 1, false},
		"conditions of another codec":     {jfCodecProfile{Type: "Video", Codec: "hevc,av1", Conditions: []jfCondition{level}}, 1, false},
		"of every codec":                  {jfCodecProfile{Type: "Video", Conditions: []jfCondition{level}}, 1, true},
		"of another container":            {jfCodecProfile{Type: "Video", Container: "mp4", Conditions: []jfCondition{level}}, 1, false},
		"one of several profiles":         {jfCodecProfile{Type: "Video", Codec: "h264", Conditions: []jfCondition{{"EqualsAny", "VideoProfile", "main|high", false}}}, 1, false},
		"none of them":                    {jfCodecProfile{Type: "Video", Codec: "h264", Conditions: []jfCondition{{"EqualsAny", "VideoProfile", "main|baseline", false}}}, 1, true},
		"SDR only":                        {jfCodecProfile{Type: "Video", Conditions: []jfCondition{{"EqualsAny", "VideoRangeType", "SDR", true}}}, 1, false},
		"not known":                       {jfCodecProfile{Type: "Video", Conditions: []jfCondition{{"LessThanEqual", "VideoBitrate", "1", false}}}, 1, false},
		"not known, but required":         {jfCodecProfile{Type: "Video", Conditions: []jfCondition{{"LessThanEqual", "VideoBitrate", "1", true}}}, 1, true},
		"a condition nobody knows":        {jfCodecProfile{Type: "Video", Conditions: []jfCondition{{"Rhymes", "VideoLevel", "1", true}}}, 1, false},
		"meant for smaller pictures":      {jfCodecProfile{Type: "Video", Conditions: []jfCondition{level}, ApplyConditions: []jfCondition{{"LessThanEqual", "Width", "1920", false}}}, 1, false},
		"too many channels":               {jfCodecProfile{Type: "VideoAudio", Codec: "aac", Conditions: []jfCondition{{"LessThanEqual", "AudioChannels", "2", false}}}, 1, true},
		"the other track has few":         {jfCodecProfile{Type: "VideoAudio", Codec: "aac", Conditions: []jfCondition{{"LessThanEqual", "AudioChannels", "2", false}}}, 2, false},
		"cannot switch the sound":         {jfCodecProfile{Type: "VideoAudio", Conditions: []jfCondition{{"Equals", "IsSecondaryAudio", "false", false}}}, 2, true},
		"the first sound needs no switch": {jfCodecProfile{Type: "VideoAudio", Conditions: []jfCondition{{"Equals", "IsSecondaryAudio", "false", false}}}, 1, false},
	} {
		p := &jfDeviceProfile{CodecProfiles: []jfCodecProfile{c.profile}}
		reason, picture := p.breaks("mkv", film, &film.Streams[c.audio])
		if (reason != "") != c.broken || c.broken && picture != (c.profile.Type == "Video") {
			t.Errorf("%s: %q, the picture %v", name, reason, picture)
		}
	}
}

// PlaybackInfo passes the player's limits on to the conversion.
func TestPlaybackLimits(t *testing.T) {
	s, srv := serverFixture(t)
	s.ffmpeg = "/usr/bin/ffmpeg" // only named
	cat, _ := s.lib.Catalog()
	it := cat.Movies[0]
	s.prober.tool = "ffprobe"
	s.prober.known[probeJob{it.Path, it.Size, it.ModTime}.key()] = probeInfo{Bitrate: 20_000_000, Streams: []streamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High 10", PixelFormat: "yuv420p10le", Level: 41}, {Index: 1, Type: "audio", Codec: "aac", Channels: 2}}}
	_, token, _ := s.auth.Login("kid", "kid-password", "tv")
	b := newBrowser(t, srv, "")
	ask := func(limit int, conditions ...map[string]any) (direct bool, url string) {
		t.Helper()
		var a struct {
			MediaSources []struct {
				SupportsDirectPlay bool
				TranscodingUrl     string
			}
		}
		profile := map[string]any{"DirectPlayProfiles": []map[string]string{{"Type": "Video"}},
			"CodecProfiles": []map[string]any{{"Type": "Video", "Codec": "h264", "Conditions": conditions}}}
		status, body := b.do("POST", "/Items/"+it.ID+"/PlaybackInfo", map[string]any{"DeviceProfile": profile, "MaxStreamingBitrate": limit},
			map[string]string{"X-Emby-Token": token})
		if status != 200 {
			t.Fatalf("PlaybackInfo: %d %s", status, body)
		}
		mustUnmarshal(t, body, &a)
		return a.MediaSources[0].SupportsDirectPlay, a.MediaSources[0].TranscodingUrl
	}
	if direct, url := ask(120_000_000); !direct || url != "" {
		t.Errorf("nothing speaks against the file: %v %s", direct, url)
	}
	if direct, url := ask(8_000_000); direct || !strings.Contains(url, "MaxStreamingBitrate=8000000") || strings.Contains(url, "AllowVideoStreamCopy") {
		t.Errorf("a slow connection: %v %s", direct, url)
	}
	eight := map[string]any{"Condition": "LessThanEqual", "Property": "VideoBitDepth", "Value": "8", "IsRequired": false}
	if direct, url := ask(0, eight); direct || !strings.Contains(url, "AllowVideoStreamCopy=false") {
		t.Errorf("no 10-bit: %v %s", direct, url)
	}
}

func TestASSToSRT(t *testing.T) {
	ass := "[Script Info]\r\nTitle: x\r\n\r\n[Events]\r\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\r\n" +
		"Comment: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,not shown\r\n" +
		"Dialogue: 0,0:00:05.50,0:00:07.00,Default,,0,0,0,,{\\i1}Second{\\i0}, with a comma\\Nand a line\r\n" +
		"Dialogue: 1,0:00:01.00,0:00:02.05,Default,,0,0,0,,{\\an8}First\\hone\r\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.05,Default,,0,0,0,,{\\an8\\bord3}First\\hone\r\n" +
		"Dialogue: 0,0:00:03.00,0:00:04.00,Sign,,0,0,0,,{\\p1}m 0 0 l 10 10{\\p0}\r\n" +
		"Dialogue: 0,0:00:03.00,0:00:04.00,Sign,,0,0,0,,{\\pos(1,2)}Shop\r\n"
	want := "1\n00:00:01,000 --> 00:00:02,050\nFirst one\n\n" +
		"2\n00:00:03,000 --> 00:00:04,000\nShop\n\n" +
		"3\n00:00:05,500 --> 00:00:07,000\nSecond, with a comma\nand a line\n\n"
	if got := assToSRT(ass); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// SSA has its fields in another order, and other names.
	ssa := "[Events]\nFormat: Marked, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: Marked=0,1:02:03.45,1:02:04.00,D,,0,0,0,,Hi\n"
	if got := assToSRT(ssa); got != "1\n01:02:03,450 --> 01:02:04,000\nHi\n\n" {
		t.Errorf("SSA: %q", got)
	}
}

func TestVTTToSRT(t *testing.T) {
	vtt := "WEBVTT - some title\n\nNOTE a remark\n\nSTYLE\n::cue { color: red }\n\nintro\n00:01.000 --> 00:02.500 align:start position:10%\n<v Ann>Hello <i>there</i> &amp; you\n\n01:00:00.000 --> 01:00:01.000\n<c.loud>Bye</c>\nnow\n"
	want := "1\n00:00:01,000 --> 00:00:02,500\nHello <i>there</i> & you\n\n2\n01:00:00,000 --> 01:00:01,000\nBye\nnow\n\n"
	if got := vttToSRT(vtt); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// Subtitle files of every kind next to a video are offered and served; the
// .srt files keep the numbers they had.
func TestSubtitleFiles(t *testing.T) {
	s, srv := serverFixture(t)
	dir := filepath.Join(s.firstRoot(), "Signs (2002)")
	os.MkdirAll(dir, 0o755)
	for name, text := range map[string]string{
		"Signs (2002).mkv":    "video",
		"Signs (2002).en.ass": "[Events]\nFormat: Start, End, Text\nDialogue: 0:00:01.00,0:00:02.00,From ASS\n",
		"Signs (2002).ru.srt": "1\n00:00:01,000 --> 00:00:02,000\nИз SRT\n",
		"Signs (2002).de.vtt": "WEBVTT\n\n00:01.000 --> 00:02.000\nAus VTT\n",
	} {
		os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
	}
	s.refresh()
	cat, _ := s.lib.Catalog()
	var it *CatItem
	for _, m := range cat.Movies {
		if m.Title == "Signs" {
			it = m
		}
	}
	if it == nil {
		t.Fatal("the film is not there")
	}
	var labels []string
	for _, st := range s.subtitleTracks(it) {
		labels = append(labels, st.Key+" "+st.Label)
	}
	if got := strings.Join(labels, ", "); got != "x0 Russian (file), x1 English (file) ASS, x2 German (file) VTT" {
		t.Errorf("tracks: %s", got)
	}
	b := newBrowser(t, srv, "kid")
	for key, want := range map[string]string{"x0": "Из SRT", "x1": "From ASS", "x2": "Aus VTT"} {
		status, body := b.get("/api/subs/" + it.ID + "/" + key + ".vtt")
		if status != 200 || !strings.HasPrefix(body, "WEBVTT") || !strings.Contains(body, "00:00:01.000 --> 00:00:02.000") || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", key, status, body)
		}
	}
}
