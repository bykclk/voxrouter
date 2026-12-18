package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func wav(seconds float64, rate int) []byte {
	n := int(seconds * float64(rate))
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + n*2))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1))
	le(uint16(1))
	le(uint32(rate))
	le(uint32(rate * 2))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(n * 2))
	b.Write(make([]byte, n*2))
	return b.Bytes()
}

func TestWAVDuration(t *testing.T) {
	d, est := Duration(t.Context(), wav(2.5, 16000), "a.wav")
	if est || math.Abs(d-2.5) > 1e-9 {
		t.Fatalf("got %v estimated=%v", d, est)
	}
}

func TestEstimateWhenUnknown(t *testing.T) {
	d, est := Duration(t.Context(), make([]byte, 16000), "a.unknownext")
	if !est || d <= 0 {
		t.Fatalf("got %v estimated=%v", d, est)
	}
}

func TestFFprobeDuration(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil || ffprobePath() == "" {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	out := filepath.Join(t.TempDir(), "tone.m4a")
	if err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", out).Run(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	d, est := Duration(t.Context(), data, "tone.m4a")
	if est || math.Abs(d-3) > 0.1 {
		t.Fatalf("got %v estimated=%v", d, est)
	}
}

func TestMIMEType(t *testing.T) {
	if m := MIMEType("x.MP3", ""); m != "audio/mpeg" {
		t.Error(m)
	}
	if m := MIMEType("x.bin", "audio/webm"); m != "audio/webm" {
		t.Error(m)
	}
	if m := MIMEType("x.m4a", "application/octet-stream"); m != "audio/mp4" {
		t.Error(m)
	}
	for _, name := range []string{"a.mp3;rm -rf", "a.$(x)", "a.verylongextension", "noext"} {
		if e := Ext(name); e != "" {
			t.Errorf("Ext(%q) = %q, want empty", name, e)
		}
	}
}
