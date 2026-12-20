package mediaoptimize

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RemuxFaststart rewrites an MP4/MOV so its moov index sits at the front of the
// file ("faststart"), without re-encoding (-c copy: seconds, no quality loss).
//
// Phone recordings usually put moov at the END: a player streaming the file
// over HTTP must then fetch the tail (or the whole clip) before the first
// frame. With moov first it starts after one small Range request.
//
// Returns the new file and a cleanup func. On any failure it returns the
// original path (and a no-op cleanup) so callers can upload it unchanged.
func RemuxFaststart(ctx context.Context, inputPath string) (string, func()) {
	noop := func() {}
	ext := strings.ToLower(filepath.Ext(inputPath))
	if ext != ".mp4" && ext != ".mov" && ext != ".m4v" && ext != "" {
		return inputPath, noop
	}
	bin := ffmpegBin()
	if bin == "" || fileSize(inputPath) == 0 {
		return inputPath, noop
	}
	dir, err := os.MkdirTemp("", "faststart_")
	if err != nil {
		return inputPath, noop
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	out := filepath.Join(dir, "faststart.mp4")
	cmd := exec.CommandContext(ctx, bin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", inputPath,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c", "copy",
		"-movflags", "+faststart",
		out,
	)
	if err := cmd.Run(); err != nil || fileSize(out) == 0 {
		cleanup()
		return inputPath, noop
	}
	return out, cleanup
}
