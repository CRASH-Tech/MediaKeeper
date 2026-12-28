package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// HDR video (HDR10, HLG) converted to H.264 as it is comes out grey and
// washed out: its numbers mean other colours and far more light than an
// ordinary screen is told to show. Conversions, screenshots and stills map
// it to SDR.
//
// The mapping is a table of colours (a 3D LUT) the server works out itself
// and ffmpeg's lut3d applies. ffmpeg can do it by formula too (zscale and
// tonemap), but not every build of it has zscale, and on the processor that
// does not keep up with a 4K film. Turning the picture into RGB and back is
// the slow part, so the table does that as well: lut3d is handed the three
// planes of the YUV picture as if they were red, green and blue.

// HDR reports video in one of the HDR transfers: "HDR10" or "HLG" as the
// Jellyfin apps name them, "" for ordinary video.
func (s *streamInfo) HDR() string {
	switch s.Transfer {
	case "smpte2084":
		return "HDR10"
	case "arib-std-b67":
		return "HLG"
	}
	return ""
}

const (
	hdrPeak = 1000.0 // cd/m²: what films are mastered for; anything brighter is white
	sdrPeak = 100.0
	lutSize = 65 // odd: the middle, where all greys are, is exactly in the table
)

// pq and pqInverse are the transfer of HDR10 (SMPTE ST 2084): from cd/m² to
// a number between 0 and 1, and back.
func pq(nits float64) float64 {
	y := math.Pow(max(nits, 0)/10000, 2610.0/16384)
	return math.Pow((3424.0/4096+2413.0/128*y)/(1+2392.0/128*y), 2523.0/32)
}

func pqInverse(v float64) float64 {
	p := math.Pow(max(v, 0), 32/2523.0)
	return 10000 * math.Pow(max(p-3424.0/4096, 0)/(2413.0/128-2392.0/128*p), 16384/2610.0)
}

// hlgLight is the light of an HLG colour on a screen of hdrPeak (BT.2100).
func hlgLight(r, g, b float64) (float64, float64, float64) {
	scene := func(v float64) float64 {
		if v <= 0.5 {
			return v * v / 3
		}
		return (math.Exp((v-0.55991073)/0.17883277) + 0.28466892) / 12
	}
	r, g, b = scene(r), scene(g), scene(b)
	system := hdrPeak * math.Pow(0.2627*r+0.6780*g+0.0593*b, 0.2)
	if r+g+b == 0 {
		system = 0
	}
	return r * system, g * system, b * system
}

// dim brings light down to what an SDR screen shows, by the curve of
// BT.2390: the darker tones stay as they are, and the bright ones are
// pressed together smoothly instead of being cut off.
func dim(nits float64) float64 {
	top := pq(hdrPeak)
	e, limit := min(pq(nits)/top, 1), pq(sdrPeak)/top
	knee := 1.5*limit - 0.5
	if e > knee {
		t := (e - knee) / (1 - knee)
		e = (2*t*t*t-3*t*t+1)*knee + (t*t*t-2*t*t+t)*(1-knee) + (3*t*t-2*t*t*t)*limit
	}
	return pqInverse(e * top)
}

// toSDR maps an HDR colour (BT.2020, as numbers of its transfer) to the
// numbers of ordinary video (BT.709).
func toSDR(kind string, r, g, b float64) (float64, float64, float64) {
	if kind == "HLG" {
		r, g, b = hlgLight(r, g, b)
	} else {
		r, g, b = pqInverse(r), pqInverse(g), pqInverse(b)
	}
	// All three by the same measure, that of the brightest: the hue stays.
	if brightest := max(r, g, b); brightest > 0 {
		by := dim(brightest) / brightest
		r, g, b = r*by, g*by, b*by
	}
	code := func(nits float64) float64 {
		return math.Pow(min(max(nits/sdrPeak, 0), 1), 1/2.2)
	}
	return code(1.6605*r - 0.5876*g - 0.0728*b),
		code(-0.1246*r + 1.1329*g - 0.0083*b),
		code(-0.0182*r - 0.1006*g + 1.1187*b)
}

// tableEntry is toSDR for the picture as video carries it: 10-bit Y'CbCr of
// limited range, here with numbers between 0 and 1.
func tableEntry(kind string, y, cb, cr float64) (float64, float64, float64) {
	y, cb, cr = (y*1023-64)/876, (cb*1023-512)/896, (cr*1023-512)/896
	clamp := func(v float64) float64 { return min(max(v, 0), 1) }
	r, b := y+1.4746*cr, y+1.8814*cb // BT.2020
	g := (y - 0.2627*r - 0.0593*b) / 0.6780
	r, g, b = toSDR(kind, clamp(r), clamp(g), clamp(b))
	y = 0.2126*r + 0.7152*g + 0.0722*b // BT.709
	cb, cr = (b-y)/1.8556, (r-y)/1.5748
	return (y*876 + 64) / 1023, (cb*896 + 512) / 1023, (cr*896 + 512) / 1023
}

var hdrTables sync.Mutex // one table is written at a time

// hdrTable is the file of the colour table for a kind of HDR, made on first
// use; "" if it cannot be written.
func (s *Server) hdrTable(kind string) string {
	path := filepath.Join(s.cacheRoot(), "hdr", strings.ToLower(kind)+".cube")
	hdrTables.Lock()
	defer hdrTables.Unlock()
	if exists(path) {
		return path
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return ""
	}
	f, err := os.CreateTemp(filepath.Dir(path), "*.tmp")
	if err != nil {
		return ""
	}
	defer os.Remove(f.Name())
	w := bufio.NewWriter(f)
	fmt.Fprintf(w, "LUT_3D_SIZE %d\n", lutSize)
	at := func(i int) float64 { return float64(i) / (lutSize - 1) }
	// The planes of a GBR picture are, in this order, green, blue and red:
	// Y takes the place of green, Cb of blue, Cr of red. In the file red
	// changes fastest.
	for cb := 0; cb < lutSize; cb++ {
		for y := 0; y < lutSize; y++ {
			for cr := 0; cr < lutSize; cr++ {
				ny, ncb, ncr := tableEntry(kind, at(y), at(cb), at(cr))
				fmt.Fprintf(w, "%.4f %.4f %.4f\n", ncr, ny, ncb)
			}
		}
	}
	err = w.Flush()
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil || os.Rename(f.Name(), path) != nil {
		return ""
	}
	return path
}

// sdrFilters are the ffmpeg filters that turn HDR video into SDR (after it
// was scaled: there is less to do then), beginning with a comma, or "" for a
// video that needs none.
func (s *Server) sdrFilters(v *streamInfo) string {
	if v == nil || v.HDR() == "" {
		return ""
	}
	table := s.hdrTable(v.HDR())
	if table == "" {
		return ""
	}
	return ",format=yuv444p10le,mergeplanes=0x000102:gbrp10le,lut3d=file=" + filterValue(table) + ":interp=tetrahedral," +
		"mergeplanes=0x000102:yuv444p10le,format=yuv420p,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709"
}

// filterValue writes a file name into a filter's options. ffmpeg reads it
// twice: as a value among options, and as a part of the chain of filters.
func filterValue(path string) string {
	if runtime.GOOS == "windows" {
		path = filepath.ToSlash(path)
	}
	path = strings.NewReplacer(`\`, `\\`, `'`, `\'`, `:`, `\:`).Replace(path)
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`, `[`, `\[`, `]`, `\]`, `,`, `\,`, `;`, `\;`).Replace(path)
}
