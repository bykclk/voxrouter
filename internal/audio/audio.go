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

// Duration returns the audio length in seconds. It reads WAV headers
// itself, asks ffprobe for other formats when it is installed, and
// otherwise estimates from the file size (estimated = true).
func Duration(ctx context.Context, data []byte, filename string) (seconds float64, estimated bool) {
	if d, ok := wavDuration(data); ok {
		return d, false
	}
	if d, ok := ffprobeDuration(ctx, data, filename); ok {
		return d, false
	}
	return estimate(len(data), Ext(filename)), true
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
