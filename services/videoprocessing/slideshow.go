package videoprocessing

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// ─────────────────────────────────────────────────────────────────────────────
// Auto listing video ("slideshow") — vertical 1080×1920 clip, kept SIMPLE:
//
//   • the listing TITLE at the top (white, soft shadow, light dark fade behind)
//   • every photo shown WHOLE (contain, never cropped) over a blurred copy of
//     itself, with a gentle ≤5% push in/out
//   • several photos → horizontal slider (slideleft push)
//   • music from the music library (music_tracks), looped/trimmed to the video
//     length, leading silence removed, faded in/out, loudness-normalised
//
// No price, plot, location, logo, badge or other overlays — by design.
// Each photo is rendered once (near-lossless intermediate) and transitions,
// fade, title and music are composed in ONE final encode.
// ─────────────────────────────────────────────────────────────────────────────

const (
	slideshowWidth  = 1080
	slideshowHeight = 1920
	slideshowFPS    = 30

	// slideshowSecPerSlide is the default per-photo duration for 2–3 photos.
	slideshowSecPerSlide = 4.0
	// slideshowTransition is the slider transition length between photos.
	slideshowTransition = 0.6
	// slideshowMaxZoom caps the gentle push so the photo is never "too zoomed".
	slideshowMaxZoom = 1.05

	// titleTop: the title starts this far from the top. The app draws its filter
	// chips over the top of the feed (≈ 48-98 pt); with the video letterboxed
	// (CONTAIN) that zone reaches ≈ 300 px of the video on small iPhones (SE), so
	// the title starts below it — otherwise it is hidden behind the chips.
	titleTop = 360

	// Photo box: the whole photo is fitted inside it (never cropped), below the
	// title (2 lines max ≈ 240 px).
	photoBoxW   = 1020
	photoBoxH   = 1120
	photoBoxTop = 630

	topBandH = 720 // soft dark fade behind the title
)

// SlideshowInput is everything FFmpeg needs to render a vertical marketing clip.
type SlideshowInput struct {
	ImagePaths  []string
	MusicPath   string // optional local path; empty = silent
	OutputPath  string
	Title       string
	Location    string
	Area        string
	Price       string
	PlotNumber  string
	CTA         string
	SecPerSlide float64 // 0 = automatic (by photo count)
}

// GenerateSlideshowMP4 renders the clip to in.OutputPath.
func GenerateSlideshowMP4(ctx context.Context, in SlideshowInput) error {
	if len(in.ImagePaths) == 0 {
		return fmt.Errorf("slideshow: no images")
	}
	ffmpeg := ffmpegPath()
	if ffmpeg == "" {
		return fmt.Errorf("slideshow: ffmpeg not found (set FFMPEG_PATH)")
	}
	n := len(in.ImagePaths)
	sec := in.SecPerSlide
	if sec <= 0 {
		sec = autoSecPerSlide(n)
	}
	total := slideshowTotalSeconds(n, sec)
	workDir := filepath.Dir(in.OutputPath)

	clips := make([]string, 0, n)
	for i, img := range in.ImagePaths {
		clip := filepath.Join(workDir, fmt.Sprintf("slide_%03d.mp4", i))
		if err := renderSlide(ctx, ffmpeg, img, clip, sec, i); err != nil {
			return fmt.Errorf("slide %d: %w", i+1, err)
		}
		clips = append(clips, clip)
	}

	full := composeLayers{music: strings.TrimSpace(in.MusicPath)}
	gradPNG := filepath.Join(workDir, "overlay_gradient.png")
	if err := writeGradientPNG(gradPNG); err != nil {
		log.Printf("⚠️ slideshow gradient png: %v", err)
	} else {
		full.gradient = gradPNG
	}
	assPath := filepath.Join(workDir, "overlay.ass")
	if err := os.WriteFile(assPath, []byte(buildOverlayASS(in, n, sec, total)), 0644); err != nil {
		log.Printf("⚠️ slideshow text overlay: %v", err)
	} else {
		full.ass = assPath
	}
	// Degrade gracefully: full → photos+music → title without music → plain.
	attempts := []composeLayers{full}
	if full.music != "" {
		attempts = append(attempts, composeLayers{music: full.music})
		noMusic := full
		noMusic.music = ""
		attempts = append(attempts, noMusic)
	}
	attempts = append(attempts, composeLayers{})

	var lastErr error
	for i, layers := range attempts {
		if err := composeFinal(ctx, ffmpeg, clips, sec, total, layers, in.OutputPath); err != nil {
			lastErr = err
			log.Printf("⚠️ slideshow compose attempt %d/%d failed: %v", i+1, len(attempts), err)
			continue
		}
		if i > 0 {
			log.Printf("⚠️ slideshow rendered with reduced design (attempt %d)", i+1)
		}
		return nil
	}
	// Last resort: hard cuts, no overlays.
	if err := concatClipsSimple(ctx, ffmpeg, clips, in.OutputPath); err != nil {
		return fmt.Errorf("slideshow compose failed: %v; concat: %w", lastErr, err)
	}
	return nil
}

// autoSecPerSlide: one photo gets a calm 7.5 s; more photos move faster.
func autoSecPerSlide(n int) float64 {
	switch {
	case n <= 1:
		return 7.5
	case n <= 3:
		return slideshowSecPerSlide
	case n <= 6:
		return 3.5
	default:
		return 3.0
	}
}

func slideshowTotalSeconds(n int, sec float64) float64 {
	if n <= 1 {
		return sec
	}
	return float64(n)*sec - float64(n-1)*slideshowTransition
}

// fitInBox returns the even-sized dimensions of an image of w×h fitted
// entirely inside boxW×boxH (aspect preserved, never cropped).
func fitInBox(w, h, boxW, boxH int) (int, int) {
	if w <= 0 || h <= 0 {
		return boxW, boxH
	}
	aspect := float64(w) / float64(h)
	fw, fh := float64(boxW), float64(boxW)/aspect
	if fh > float64(boxH) {
		fh = float64(boxH)
		fw = fh * aspect
	}
	even := func(v float64) int {
		i := int(math.Round(v))
		if i%2 == 1 {
			i--
		}
		if i < 2 {
			i = 2
		}
		return i
	}
	return even(fw), even(fh)
}

// zoomExpr alternates a gentle push-in / pull-out, capped at slideshowMaxZoom.
func zoomExpr(index, frames int) string {
	d := slideshowMaxZoom - 1
	if index%2 == 0 {
		return fmt.Sprintf("1+%.4f*on/%d", d, frames)
	}
	return fmt.Sprintf("%.4f-%.4f*on/%d", slideshowMaxZoom, d, frames)
}

// renderSlide renders one photo as a sec-long clip: blurred backdrop + the
// whole photo centred in the photo box with a gentle push.
func renderSlide(ctx context.Context, ffmpeg, imagePath, outPath string, sec float64, index int) error {
	frames := int(math.Round(sec * slideshowFPS))
	if frames < slideshowFPS {
		frames = slideshowFPS
	}

	bg := fmt.Sprintf(
		"[0:v]scale=%d:%d:force_original_aspect_ratio=increase,crop=%d:%d,"+
			"scale=270:480,gblur=sigma=9,scale=%d:%d:flags=bicubic,"+
			"eq=brightness=-0.10:saturation=1.12,setsar=1[bg]",
		slideshowWidth, slideshowHeight, slideshowWidth, slideshowHeight,
		slideshowWidth, slideshowHeight,
	)

	var fg string
	w, h, err := probeImageSize(ctx, imagePath)
	if err == nil && w > 0 && h > 0 {
		fw, fh := fitInBox(w, h, photoBoxW, photoBoxH)
		// Upscale 2× before zoompan so the slow push is smooth (no jitter).
		fg = fmt.Sprintf(
			"[1:v]scale=%d:%d:flags=lanczos,setsar=1,"+
				"zoompan=z='%s':x='iw/2-(iw/zoom/2)':y='ih/2-(ih/zoom/2)':d=%d:s=%dx%d:fps=%d,setsar=1[fg]",
			fw*2, fh*2, zoomExpr(index, frames), frames, fw, fh, slideshowFPS,
		)
	} else {
		log.Printf("⚠️ slideshow: could not probe %s (%v) — static fit", filepath.Base(imagePath), err)
		fg = fmt.Sprintf(
			"[1:v]scale=%d:%d:force_original_aspect_ratio=decrease:flags=lanczos,setsar=1,"+
				"loop=loop=-1:size=1,fps=%d[fg]",
			photoBoxW, photoBoxH, slideshowFPS,
		)
	}

	filter := bg + ";" + fg + ";" + fmt.Sprintf(
		"[bg][fg]overlay=x=(W-w)/2:y=%d+(%d-h)/2:shortest=1,fps=%d,format=yuv420p[v]",
		photoBoxTop, photoBoxH, slideshowFPS,
	)
	args := []string{
		"-y",
		"-loop", "1", "-framerate", fmt.Sprint(slideshowFPS), "-t", fmt.Sprintf("%.3f", sec), "-i", imagePath,
		"-i", imagePath,
		"-filter_complex", filter,
		"-map", "[v]",
		"-t", fmt.Sprintf("%.3f", sec),
		// Near-lossless intermediate: the only lossy encode is the final one.
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "14",
		"-pix_fmt", "yuv420p", "-an", outPath,
	}
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg slide: %w: %s", err, trimFFmpegOut(out))
	}
	return nil
}

type composeLayers struct {
	gradient string
	ass      string
	music    string
}

// composeFinal: slider transitions + top fade + title + music, one encode.
func composeFinal(ctx context.Context, ffmpeg string, clips []string, sec, total float64, l composeLayers, outPath string) error {
	args := []string{"-y"}
	for _, c := range clips {
		args = append(args, "-i", c)
	}
	idx := len(clips)

	var f strings.Builder
	cur := "[0:v]"
	if len(clips) > 1 {
		offset := sec - slideshowTransition
		for i := 1; i < len(clips); i++ {
			out := fmt.Sprintf("[x%d]", i)
			fmt.Fprintf(&f, "%s[%d:v]xfade=transition=slideleft:duration=%.3f:offset=%.3f%s;",
				cur, i, slideshowTransition, offset, out)
			cur = out
			offset += sec - slideshowTransition
		}
	}
	fmt.Fprintf(&f, "%sfps=%d,format=yuv420p,setsar=1[base]", cur, slideshowFPS)
	cur = "[base]"

	if l.gradient != "" {
		args = append(args, "-loop", "1", "-framerate", fmt.Sprint(slideshowFPS), "-i", l.gradient)
		fmt.Fprintf(&f, ";[%d:v]format=rgba[grad];%s[grad]overlay=0:0:shortest=1:format=auto[g]", idx, cur)
		cur = "[g]"
		idx++
	}
	if l.ass != "" {
		fmt.Fprintf(&f, ";%sass=filename='%s'[t]", cur, escapeFilterPath(l.ass))
		cur = "[t]"
	}
	fmt.Fprintf(&f, ";%sformat=yuv420p[v]", cur)

	hasAudio := false
	if l.music != "" {
		args = append(args, "-stream_loop", "-1", "-i", l.music)
		fadeOut := math.Min(1.8, total/4)
		fmt.Fprintf(&f, ";[%d:a]silenceremove=start_periods=1:start_threshold=-45dB,"+
			"aresample=44100,atrim=duration=%.3f,asetpts=PTS-STARTPTS,"+
			"afade=t=in:st=0:d=0.8,afade=t=out:st=%.3f:d=%.3f,"+
			"loudnorm=I=-15:TP=-1.5:LRA=11,aresample=44100,aformat=channel_layouts=stereo[a]",
			idx, total, math.Max(0, total-fadeOut), fadeOut)
		idx++
		hasAudio = true
	}

	args = append(args, "-filter_complex", f.String(), "-map", "[v]")
	if hasAudio {
		args = append(args, "-map", "[a]", "-c:a", "aac", "-b:a", "160k", "-ar", "44100")
	} else {
		args = append(args, "-an")
	}
	args = append(args,
		"-c:v", "libx264", "-preset", "medium", "-crf", "20",
		"-profile:v", "high", "-pix_fmt", "yuv420p", "-r", fmt.Sprint(slideshowFPS),
		"-t", fmt.Sprintf("%.3f", total),
		"-movflags", "+faststart",
		outPath,
	)
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg compose: %w: %s", err, trimFFmpegOut(out))
	}
	return nil
}

// ── Text overlay (ASS, rendered by libass: Arabic shaping + RTL + font fallback) ─

func containsArabic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Arabic, r) {
			return true
		}
	}
	return false
}

// fontFor picks Noto Sans Arabic for Arabic text and Noto Sans otherwise (one
// consistent type family). libass falls back per glyph via fontconfig.
func fontFor(s string) string {
	if containsArabic(s) {
		return "Noto Sans Arabic"
	}
	return "Noto Sans"
}

// assText makes user text safe inside an ASS Dialogue line.
func assText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, `\`, "/")
	s = strings.ReplaceAll(s, "{", "(")
	s = strings.ReplaceAll(s, "}", ")")
	return s
}

func assTime(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	cs := int(math.Round(sec * 100))
	h := cs / 360000
	m := (cs / 6000) % 60
	s := (cs / 100) % 60
	return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, cs%100)
}

// titleFontSize: clear but not shouting; Arabic glyphs read smaller at the
// same size, so Arabic titles get +20%.
func titleFontSize(title string) int {
	size := titleBaseFontSize(title)
	if containsArabic(title) {
		size = size * 120 / 100
	}
	return size
}

// titleBaseFontSize is the Latin size (Arabic glyphs are drawn 20% larger to
// look the same size).
func titleBaseFontSize(title string) int {
	size := 62
	switch n := len([]rune(title)); {
	case n <= 24:
		size = 78
	case n <= 48:
		size = 70
	}
	return size
}

// latinRun: a Latin word/code inside an Arabic title (e.g. "H8", "socogim",
// "NC_57"), digits included so "H8" is drawn in one font.
var latinRun = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_\-./]*`)

// mixedScriptTitle draws Latin runs of an Arabic title in Noto Sans at the base
// size. Otherwise libass falls back per glyph at the enlarged Arabic size:
// Latin letters come out too big and digits inside codes ("H8") too small.
func mixedScriptTitle(title string) string {
	if !containsArabic(title) {
		return title
	}
	base := titleBaseFontSize(title)
	return latinRun.ReplaceAllStringFunc(title, func(run string) string {
		return fmt.Sprintf("{\\fnNoto Sans\\fs%d}%s{\\r\\blur1}", base, run)
	})
}

// buildOverlayASS builds the subtitle script: the listing title only, top
// centre, white with a soft shadow, wrapped to the frame width.
func buildOverlayASS(in SlideshowInput, n int, sec, total float64) string {
	_ = n
	_ = sec
	title := truncateRunes(assText(in.Title), 90)

	var b strings.Builder
	b.WriteString("[Script Info]\nScriptType: v4.00+\n")
	fmt.Fprintf(&b, "PlayResX: %d\nPlayResY: %d\n", slideshowWidth, slideshowHeight)
	b.WriteString("WrapStyle: 0\nScaledBorderAndShadow: yes\n\n")
	b.WriteString("[V4+ Styles]\n")
	b.WriteString("Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n")
	// White, bold, no outline, soft 2px shadow (BackColour = shadow colour).
	fmt.Fprintf(&b, "Style: Title,%s,%d,&H00FFFFFF,&H00FFFFFF,&H00000000,&H99000000,-1,0,0,0,100,100,0,0,1,0,2,8,80,80,%d,1\n",
		fontFor(title), titleFontSize(title), titleTop)
	b.WriteString("\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	if title != "" {
		// \blur1 softens the shadow edge.
		fmt.Fprintf(&b, "Dialogue: 0,%s,%s,Title,,0,0,0,,{\\blur1}%s\n", assTime(0), assTime(total+0.5), mixedScriptTitle(title))
	}
	return b.String()
}

// writeGradientPNG writes a 1080×1920 transparent PNG with a soft dark fade
// at the top only (keeps the white title readable on bright photos).
func writeGradientPNG(path string) error {
	img := image.NewNRGBA(image.Rect(0, 0, slideshowWidth, slideshowHeight))
	for y := 0; y < topBandH; y++ {
		a := 0.62 * math.Pow(1-float64(y)/float64(topBandH), 1.6)
		c := color.NRGBA{0, 0, 0, uint8(math.Min(255, a*255))}
		for x := 0; x < slideshowWidth; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

// escapeFilterPath quotes a file path for use inside a filtergraph option.
func escapeFilterPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	p = strings.ReplaceAll(p, `'`, `'\''`)
	return strings.ReplaceAll(p, ":", `\:`)
}

// ── helpers ──────────────────────────────────────────────────────────────────

func probeImageSize(ctx context.Context, imagePath string) (width, height int, err error) {
	probe := ffprobePath()
	if probe == "" {
		return 0, 0, fmt.Errorf("ffprobe not found")
	}
	args := []string{
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height",
		"-of", "csv=p=0:s=x",
		imagePath,
	}
	out, err := exec.CommandContext(ctx, probe, args...).CombinedOutput()
	if err != nil {
		return 0, 0, fmt.Errorf("ffprobe: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "x")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("unexpected ffprobe output: %q", strings.TrimSpace(string(out)))
	}
	fmt.Sscanf(parts[0], "%d", &width)
	fmt.Sscanf(parts[1], "%d", &height)
	if width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("invalid dimensions: %dx%d", width, height)
	}
	return width, height, nil
}

func ffprobePath() string {
	if p := strings.TrimSpace(os.Getenv("FFPROBE_PATH")); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		return p
	}
	ff := ffmpegPath()
	if ff == "" {
		return ""
	}
	dir := filepath.Dir(ff)
	for _, name := range []string{"ffprobe.exe", "ffprobe"} {
		candidate := filepath.Join(dir, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func concatClipsSimple(ctx context.Context, ffmpeg string, clips []string, outPath string) error {
	listPath := filepath.Join(filepath.Dir(outPath), "concat.txt")
	var b strings.Builder
	for _, c := range clips {
		b.WriteString("file '")
		b.WriteString(strings.ReplaceAll(c, "'", `'\\''`))
		b.WriteString("'\n")
	}
	if err := os.WriteFile(listPath, []byte(b.String()), 0644); err != nil {
		return err
	}
	args := []string{
		"-y", "-f", "concat", "-safe", "0", "-i", listPath,
		"-c:v", "libx264", "-preset", "medium", "-crf", "20",
		"-pix_fmt", "yuv420p", "-an", "-movflags", "+faststart", outPath,
	}
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg concat: %w: %s", err, trimFFmpegOut(out))
	}
	return nil
}

// truncateRunes shortens s to max characters (rune-safe — never cuts inside an
// Arabic letter) and adds an ellipsis.
func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if max <= 0 || len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max])) + "…"
}

func trimFFmpegOut(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		return s[len(s)-400:]
	}
	return s
}

func copyFile(src, dst string) error {
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, in, 0644)
}

// SlideshowDuration estimates total runtime for progress UI.
func SlideshowDuration(imageCount int, secPerSlide float64) time.Duration {
	if imageCount < 1 {
		imageCount = 1
	}
	if secPerSlide <= 0 {
		secPerSlide = autoSecPerSlide(imageCount)
	}
	return time.Duration(slideshowTotalSeconds(imageCount, secPerSlide) * float64(time.Second))
}

// slideshowFontsStatus reports which overlay fonts are installed (startup log).
// libass finds them through fontconfig by family name.
func slideshowFontsStatus() string {
	found := func(patterns ...string) bool {
		for _, p := range patterns {
			if m, _ := filepath.Glob(p); len(m) > 0 {
				return true
			}
		}
		return false
	}
	latin := found("/usr/share/fonts/dejavu/DejaVuSans*.ttf", "/usr/share/fonts/truetype/dejavu/DejaVuSans*.ttf", `C:\Windows\Fonts\DejaVuSans*.ttf`)
	arabic := found("/usr/share/fonts/noto/NotoSansArabic*", "/usr/share/fonts/truetype/noto/NotoSansArabic*", `C:\Windows\Fonts\NotoSansArabic*`)
	return fmt.Sprintf("dejavu=%v noto-arabic=%v", latin, arabic)
}
