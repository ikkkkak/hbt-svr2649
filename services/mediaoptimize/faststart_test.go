package mediaoptimize

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// moovBeforeMdat reports whether the top-level moov box comes before mdat.
func moovBeforeMdat(t *testing.T, path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m, d := bytes.Index(b, []byte("moov")), bytes.Index(b, []byte("mdat"))
	if m < 0 || d < 0 {
		t.Fatalf("no moov/mdat in %s", path)
	}
	return m < d
}

func TestRemuxFaststart(t *testing.T) {
	bin := ffmpegBin()
	if bin == "" {
		t.Skip("ffmpeg not installed")
	}
	in := filepath.Join(t.TempDir(), "phone.mp4")
	// Default ffmpeg MP4 muxing writes moov at the END (like phone cameras).
	if err := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=320x568:rate=30:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", in).Run(); err != nil {
		t.Skipf("cannot make sample: %v", err)
	}
	if moovBeforeMdat(t, in) {
		t.Fatal("sample already faststart; test is meaningless")
	}
	out, cleanup := RemuxFaststart(context.Background(), in)
	defer cleanup()
	if out == in {
		t.Fatal("remux failed")
	}
	if !moovBeforeMdat(t, out) {
		t.Fatal("moov still after mdat")
	}
	// Bad input → original path back, nothing to clean.
	bad := filepath.Join(t.TempDir(), "bad.mp4")
	_ = os.WriteFile(bad, []byte("not a video"), 0o644)
	if p, c := RemuxFaststart(context.Background(), bad); p != bad {
		c()
		t.Fatal("bad input should return the original path")
	}
}
