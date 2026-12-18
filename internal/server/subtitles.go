package server

import (
	"fmt"
	"strings"

	"github.com/bykclk/voxrouter/internal/stt"
)

// cues picks subtitle cues: provider segments when present, otherwise words
// grouped into short lines, otherwise one cue for the whole clip.
func cues(t *stt.Transcript, duration float64) []stt.Segment {
	if len(t.Segments) > 0 {
		return t.Segments
	}
	if len(t.Words) > 0 {
		var out []stt.Segment
		var cur []string
		start := t.Words[0].Start
		for i, w := range t.Words {
			cur = append(cur, w.Word)
			last := i == len(t.Words)-1
			if last || len(cur) >= 12 || w.End-start >= 6 {
				out = append(out, stt.Segment{Start: start, End: w.End, Text: strings.Join(cur, " ")})
				cur = cur[:0]
				if !last {
					start = t.Words[i+1].Start
				}
			}
		}
		return out
	}
	return []stt.Segment{{Start: 0, End: duration, Text: t.Text}}
}

func srt(cs []stt.Segment) string {
	var b strings.Builder
	for i, c := range cs {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, stamp(c.Start, ","), stamp(c.End, ","), strings.TrimSpace(c.Text))
	}
	return b.String()
}

func vtt(cs []stt.Segment) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, c := range cs {
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", stamp(c.Start, "."), stamp(c.End, "."), strings.TrimSpace(c.Text))
	}
	return b.String()
}

// stamp formats seconds as HH:MM:SS,mmm (SRT) or HH:MM:SS.mmm (VTT).
func stamp(sec float64, sep string) string {
	ms := int64(max(sec, 0)*1000 + 0.5)
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, sep, ms%1000)
}
