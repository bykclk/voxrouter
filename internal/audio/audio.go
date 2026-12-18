// Package audio inspects uploaded audio: format and duration. Duration
// matters before routing, because quotas and prices are per audio second.
package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var mimeByExt = map[string]string{
	"mp3": "audio/mpeg", "mpga": "audio/mpeg", "mpeg": "audio/mpeg",
	"wav": "audio/wav", "m4a": "audio/mp4", "mp4": "audio/mp4", "aac": "audio/aac",
	"ogg": "audio/ogg", "oga": "audio/ogg", "opus": "audio/ogg", "webm": "audio/webm",
	"flac": "audio/flac", "amr": "audio/amr", "aiff": "audio/aiff", "aif": "audio/aiff",
}

var plainExt = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// Ext returns the lower-case file extension without the dot, or "" when it
// is not plain letters and digits. The filename comes from the client and
// the extension ends up in temp file names and S3 keys.
func Ext(filename string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	if !plainExt.MatchString(ext) {
		return ""
	}
	return ext
}

// MIMEType prefers a specific type sent by the client and falls back to
// the file extension.
func MIMEType(filename, given string) string {
	if given != "" && given != "application/octet-stream" {
		return given
	}
	if m, ok := mimeByExt[Ext(filename)]; ok {
		return m
	}
	return "application/octet-stream"
}

// Duration returns the audio length in seconds. It reads WAV, Ogg
// (Opus, Vorbis) and MP4/M4A headers itself, asks ffprobe for other formats
// when it is installed, and otherwise estimates from the file size
// (estimated = true).
func Duration(ctx context.Context, data []byte, filename string) (seconds float64, estimated bool) {
	for _, parse := range []func([]byte) (float64, bool){wavDuration, oggDuration, mp4Duration} {
		if d, ok := parse(data); ok && d > 0 && d < 24*3600 {
			return d, false
		}
	}
	if d, ok := ffprobeDuration(ctx, data, filename); ok {
		return d, false
	}
	return estimate(len(data), Ext(filename)), true
}

// oggDuration reads the granule position of the last Ogg page: samples at
// 48 kHz minus the pre-skip for Opus, at the stream's rate for Vorbis.
// Telegram voice messages are Ogg/Opus.
func oggDuration(b []byte) (float64, bool) {
	if len(b) < 28 || !bytes.HasPrefix(b, []byte("OggS")) {
		return 0, false
	}
	head := b[:min(len(b), 512)]
	var rate float64
	var preSkip int64
	if i := bytes.Index(head, []byte("OpusHead")); i >= 0 && i+12 <= len(b) {
		rate, preSkip = 48000, int64(binary.LittleEndian.Uint16(b[i+10:i+12]))
	} else if i := bytes.Index(head, []byte("\x01vorbis")); i >= 0 && i+16 <= len(b) {
		rate = float64(binary.LittleEndian.Uint32(b[i+12 : i+16]))
	}
	if rate <= 0 {
		return 0, false
	}
	// Walk back to the last real page header with a granule position; a
	// page where no packet ends carries -1.
	for j := bytes.LastIndex(b, []byte("OggS")); j >= 0; j = bytes.LastIndex(b[:j], []byte("OggS")) {
		if j+14 > len(b) || b[j+4] != 0 {
			continue
		}
		g := int64(binary.LittleEndian.Uint64(b[j+6 : j+14]))
		if g > preSkip {
			return float64(g-preSkip) / rate, true
		}
	}
	return 0, false
}

// mp4Duration reads the movie header (moov/mvhd) of an MP4 or M4A file.
// Telegram round videos are MP4.
func mp4Duration(b []byte) (float64, bool) {
	moov, ok := mp4Box(b, "moov")
	if !ok {
		return 0, false
	}
	mvhd, ok := mp4Box(moov, "mvhd")
	if !ok || len(mvhd) < 20 {
		return 0, false
	}
	var scale, dur uint64
	if mvhd[0] == 1 { // version 1: 64-bit times
		if len(mvhd) < 32 {
			return 0, false
		}
		scale, dur = uint64(binary.BigEndian.Uint32(mvhd[20:24])), binary.BigEndian.Uint64(mvhd[24:32])
	} else {
		scale, dur = uint64(binary.BigEndian.Uint32(mvhd[12:16])), uint64(binary.BigEndian.Uint32(mvhd[16:20]))
	}
	if scale == 0 {
		return 0, false
	}
	return float64(dur) / float64(scale), true
}

// mp4Box returns the payload of the first box of type typ among the boxes
// laid out in b.
func mp4Box(b []byte, typ string) ([]byte, bool) {
	for off := 0; off+8 <= len(b); {
		size := uint64(binary.BigEndian.Uint32(b[off : off+4]))
		hdr := uint64(8)
		switch size {
		case 0: // to the end of the file
			size = uint64(len(b) - off)
		case 1: // 64-bit size follows the type
			if off+16 > len(b) {
				return nil, false
			}
			size, hdr = binary.BigEndian.Uint64(b[off+8:off+16]), 16
		}
		if size < hdr || uint64(off)+size > uint64(len(b)) {
			return nil, false
		}
		if string(b[off+4:off+8]) == typ {
			return b[uint64(off)+hdr : uint64(off)+size], true
		}
		off += int(size)
	}
	return nil, false
}

// wavDuration parses RIFF/WAVE chunks: data size / byte rate.
func wavDuration(b []byte) (float64, bool) {
	if len(b) < 12 || !bytes.Equal(b[0:4], []byte("RIFF")) || !bytes.Equal(b[8:12], []byte("WAVE")) {
		return 0, false
	}
	var byteRate uint32
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := binary.LittleEndian.Uint32(b[off+4 : off+8])
		body := off + 8
		switch id {
		case "fmt ":
			if body+12 <= len(b) {
				byteRate = binary.LittleEndian.Uint32(b[body+8 : body+12])
			}
		case "data":
			if byteRate == 0 {
				return 0, false
			}
			// Streamed WAVs may carry a bogus size; trust the bytes we have.
			n := min(int64(size), int64(len(b)-body))
			return float64(n) / float64(byteRate), true
		}
		off = body + int(size) + int(size%2)
	}
	return 0, false
}

var ffprobePath = sync.OnceValue(func() string {
	p, _ := exec.LookPath("ffprobe")
	return p
})

func ffprobeDuration(ctx context.Context, data []byte, filename string) (float64, bool) {
	bin := ffprobePath()
	if bin == "" {
		return 0, false
	}
	// A temp file (not stdin) so containers like m4a, whose index may sit
	// at the end, can be seeked.
	f, err := os.CreateTemp("", "voxrouter-*."+cmpExt(Ext(filename)))
	if err != nil {
		return 0, false
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(data)
	if cerr := f.Close(); werr != nil || cerr != nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", f.Name()).Output()
	if err != nil {
		return 0, false
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

func cmpExt(ext string) string {
	if ext == "" {
		return "bin"
	}
	return ext
}

// estimate guesses duration from size with a typical bitrate per format.
// It errs towards longer durations so quota checks stay conservative.
func estimate(size int, ext string) float64 {
	kbps := 96.0
	switch ext {
	case "wav":
		kbps = 256 // 16 kHz, 16-bit mono
	case "flac":
		kbps = 400
	case "mp3", "mpga", "mpeg":
		kbps = 128
	case "ogg", "oga", "opus", "webm":
		kbps = 32
	case "amr":
		kbps = 12
	}
	return float64(size) * 8 / (kbps * 1000)
}
