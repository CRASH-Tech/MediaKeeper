package main

import (
	"fmt"
	"strconv"
	"strings"
)

// The conditions of a device profile. Beyond the containers and codecs it
// plays (DirectPlayProfiles), an app may say what of a codec its player
// takes: "H.264 up to level 4.1", "no 10-bit H.264", "at most six channels
// of AAC". A file that breaks a condition would show a black screen or play
// without sound, so it is converted.

// jfCondition is one of them. Values are written as text whatever they are.
type jfCondition struct {
	Condition  string // Equals, NotEquals, LessThanEqual, GreaterThanEqual, EqualsAny ("a|b")
	Property   string // VideoLevel, AudioChannels ...
	Value      string
	IsRequired bool // not met either when the value of the file is not known
}

// jfCodecProfile are the conditions of one or several codecs.
type jfCodecProfile struct {
	Type             string // Video; VideoAudio: the sound of a video; Audio: music
	Codec, Container string // comma-separated; empty for all
	Conditions       []jfCondition
	ApplyConditions  []jfCondition // it counts only for files that meet these
}

// bits is the bit depth of a video track.
func (s *streamInfo) bits() int {
	for _, n := range []int{10, 12} {
		if strings.Contains(s.PixelFormat, "p"+strconv.Itoa(n)) || strings.Contains(s.PixelFormat, "p0"+strconv.Itoa(n)) {
			return n
		}
	}
	return max(s.BitDepth, 8)
}

// jfProperties are the values of a file that conditions are about; what is
// not known is left out.
func jfProperties(info probeInfo, audio *streamInfo) map[string]string {
	out := map[string]string{}
	number := func(name string, n int) {
		if n > 0 {
			out[name] = strconv.Itoa(n)
		}
	}
	text := func(name, value string) {
		if value != "" {
			out[name] = value
		}
	}
	yes := func(name string, v bool) { out[name] = strconv.FormatBool(v) }
	videos, audios := 0, 0
	var first *streamInfo // the audio track played unless another is chosen
	for i := range info.Streams {
		switch st := &info.Streams[i]; st.Type {
		case "video":
			videos++
		case "audio":
			audios++
			if first == nil || st.Default && !first.Default {
				first = st
			}
		}
	}
	number("NumStreams", len(info.Streams))
	number("NumVideoStreams", videos)
	number("NumAudioStreams", audios)
	if v := info.stream("video"); v != nil {
		number("Width", v.Width)
		number("Height", v.Height)
		number("VideoLevel", v.Level)
		number("VideoBitrate", v.BitRate)
		number("VideoBitDepth", v.bits())
		number("RefFrames", v.Refs)
		text("VideoProfile", v.Profile)
		if v.FrameRate > 0 {
			out["VideoFramerate"] = strconv.FormatFloat(v.FrameRate, 'f', -1, 64)
		}
		text("VideoRangeType", firstNonEmpty(v.HDR(), "SDR"))
		yes("IsInterlaced", v.Interlaced())
		yes("IsAnamorphic", false)
		yes("IsAvc", v.Codec == "h264")
	}
	if audio != nil {
		number("AudioChannels", audio.Channels)
		number("AudioBitrate", audio.BitRate)
		number("AudioSampleRate", audio.SampleRate)
		number("AudioBitDepth", audio.BitDepth)
		text("AudioProfile", audio.Profile)
		yes("IsSecondaryAudio", audio != first)
	}
	return out
}

// met tells whether a condition holds. One this server does not know about,
// or cannot make sense of, does: the file is then tried as it is.
func (c jfCondition) met(values map[string]string) bool {
	value, known := "", false
	for name, v := range values {
		if strings.EqualFold(name, c.Property) {
			value, known = v, true
		}
	}
	if !known {
		return !c.IsRequired
	}
	same := func(a, b string) bool {
		x, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
		y, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
		if err1 == nil && err2 == nil {
			return x == y
		}
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	switch strings.ToLower(c.Condition) {
	case "equals":
		return same(value, c.Value)
	case "notequals":
		return !same(value, c.Value)
	case "equalsany":
		for _, one := range strings.Split(c.Value, "|") {
			if same(value, one) {
				return true
			}
		}
		return false
	case "lessthanequal", "greaterthanequal":
		have, err1 := strconv.ParseFloat(value, 64)
		limit, err2 := strconv.ParseFloat(strings.TrimSpace(c.Value), 64)
		if err1 != nil || err2 != nil {
			return true
		}
		if strings.EqualFold(c.Condition, "LessThanEqual") {
			return have <= limit
		}
		return have >= limit
	}
	return true
}

// breaks finds what of a file the player does not take, in the tracks that
// will play: "" when all is well. picture says that it is the video track.
func (p *jfDeviceProfile) breaks(container string, info probeInfo, audio *streamInfo) (reason string, picture bool) {
	values := jfProperties(info, audio)
	names := jfContainers[container]
	if names == nil {
		names = []string{container}
	}
	check := func(kind string, codec string) string {
		for _, cp := range p.CodecProfiles {
			if !strings.EqualFold(cp.Type, kind) || !listed(cp.Codec, codec) || !listed(cp.Container, names...) {
				continue
			}
			applies := true
			for _, c := range cp.ApplyConditions {
				applies = applies && c.met(values)
			}
			if !applies {
				continue
			}
			for _, c := range cp.Conditions {
				if !c.met(values) {
					return fmt.Sprintf("%s %s: %s is not %s %s", kind, codec, c.Property, c.Condition, c.Value)
				}
			}
		}
		return ""
	}
	if v := info.stream("video"); v != nil {
		if reason := check("Video", v.Codec); reason != "" {
			return reason, true
		}
	}
	if audio != nil {
		return check("VideoAudio", audio.Codec), false
	}
	return "", false
}
