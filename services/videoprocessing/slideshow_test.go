package videoprocessing

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestFitInBoxNeverCropsAndStaysEven(t *testing.T) {
	cases := []struct{ w, h int }{{2464, 1856}, {1080, 1920}, {513, 486}, {4000, 1000}, {600, 3000}}
	for _, c := range cases {
		fw, fh := fitInBox(c.w, c.h, photoBoxW, photoBoxH)
		if fw > photoBoxW || fh > photoBoxH {
			t.Fatalf("%dx%d → %dx%d exceeds box", c.w, c.h, fw, fh)
		}
		if fw%2 != 0 || fh%2 != 0 {
			t.Fatalf("%dx%d → %dx%d not even", c.w, c.h, fw, fh)
		}
		if fw != photoBoxW && fh != photoBoxH && fw != photoBoxW-1 && fh != photoBoxH-1 {
			t.Fatalf("%dx%d → %dx%d does not fill box on any side", c.w, c.h, fw, fh)
		}
		in, out := float64(c.w)/float64(c.h), float64(fw)/float64(fh)
		if d := in/out - 1; d > 0.02 || d < -0.02 {
			t.Fatalf("%dx%d aspect changed: %.3f → %.3f", c.w, c.h, in, out)
		}
	}
}

func TestZoomIsGentle(t *testing.T) {
	if slideshowMaxZoom > 1.06 {
		t.Fatalf("max zoom %.2f is too strong", slideshowMaxZoom)
	}
}

func TestTimings(t *testing.T) {
	if got := slideshowTotalSeconds(1, autoSecPerSlide(1)); got != 7.5 {
		t.Fatalf("single photo total = %v", got)
	}
	if got := slideshowTotalSeconds(3, 4); got != 3*4-2*slideshowTransition {
		t.Fatalf("3 photos total = %v", got)
	}
}

func TestOverlayASSIsTitleOnly(t *testing.T) {
	in := SlideshowInput{
		Title:      "أرض للبيع في تفرغ زينة {قريبة من البحر}",
		Price:      "12 000 000 MRU",
		Area:       "600 m²",
		PlotNumber: "Plot #1013",
		Location:   "Tevragh Zeina, Nouakchott",
		CTA:        "Découvrir sur Meskeny",
	}
	ass := buildOverlayASS(in, 3, 4, slideshowTotalSeconds(3, 4))
	for _, want := range []string{"PlayResX: 1080", "Style: Title,Noto Sans Arabic,", "قريبة من البحر"} {
		if !strings.Contains(ass, want) {
			t.Fatalf("ASS missing %q:\n%s", want, ass)
		}
	}
	for _, banned := range []string{"MRU", "Plot", "m²", "Nouakchott", "Meskeny", "MESKENY"} {
		if strings.Contains(ass, banned) {
			t.Fatalf("video must show the title only, found %q:\n%s", banned, ass)
		}
	}
	if strings.Contains(ass, "{قريبة") {
		t.Fatal("user braces must be neutralised (they start ASS override blocks)")
	}
	if n := strings.Count(ass, "Dialogue:"); n != 1 {
		t.Fatalf("want exactly 1 text event (the title), got %d", n)
	}
	if !strings.Contains(buildOverlayASS(SlideshowInput{Title: "Terrain"}, 1, 7.5, 7.5), "Style: Title,Noto Sans,") {
		t.Fatal("Latin titles use Noto Sans")
	}
	if strings.Contains(buildOverlayASS(SlideshowInput{}, 1, 7.5, 7.5), "Dialogue:") {
		t.Fatal("no title → no text at all")
	}
}

func TestTruncateRunesIsRuneSafe(t *testing.T) {
	got := truncateRunes("أرض للبيع في تفرغ زينة", 5)
	if got != "أرض ل…" {
		t.Fatalf("got %q", got)
	}
}

// TestRenderSample renders a real clip when SLIDESHOW_RENDER_SAMPLE points to a
// folder of photos (needs ffmpeg). Output: <folder>/out.mp4.
func TestRenderSample(t *testing.T) {
	dir := os.Getenv("SLIDESHOW_RENDER_SAMPLE")
	if dir == "" {
		t.Skip("set SLIDESHOW_RENDER_SAMPLE=<folder of photos> to render a sample")
	}
	var imgs []string
	for _, pat := range []string{"*.jpg", "*.jpeg", "*.png", "*.webp"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		imgs = append(imgs, m...)
	}
	sort.Strings(imgs)
	if len(imgs) == 0 {
		t.Fatal("no photos in " + dir)
	}
	work := t.TempDir()
	music := filepath.Join(work, "music.m4a")
	// 6 s of tone with 1 s of leading silence: exercises loop + silence trim.
	gen := exec.Command(ffmpegPath(), "-y", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=1",
		"-f", "lavfi", "-i", "sine=frequency=330:duration=5", "-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1[a]",
		"-map", "[a]", "-c:a", "aac", music)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("music gen: %v %s", err, out)
	}
	title := os.Getenv("SLIDESHOW_SAMPLE_TITLE")
	if title == "" {
		title = "أرض سكنية للبيع في تفرغ زينة قريبة من الشاطئ"
	}
	out := filepath.Join(dir, "out.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	start := time.Now()
	err := GenerateSlideshowMP4(ctx, SlideshowInput{
		ImagePaths: imgs,
		MusicPath:  music,
		OutputPath: filepath.Join(work, "slideshow.mp4"),
		Title:      title,
		Location:   "Tevragh Zeina, Nouakchott",
		Area:       "600 m²",
		Price:      "12 000 000 MRU",
		PlotNumber: "Plot #1013",
		CTA:        "Découvrir sur Meskeny",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := copyFile(filepath.Join(work, "slideshow.mp4"), out); err != nil {
		t.Fatal(err)
	}
	t.Logf("rendered %d photo(s) in %s → %s", len(imgs), time.Since(start).Round(time.Millisecond), out)
}

// The app draws its filter chips over the top of the feed. With the video
// letterboxed on a small iPhone (375x667, page 587 pt) the chips reach 98 pt
// = ~320 px of the video: the title must start below that, and above the photo.
func TestTitleClearsAppTopBar(t *testing.T) {
	scale := 587.0 / float64(slideshowHeight) // iPhone SE: height-limited letterbox
	if float64(titleTop)*scale < 98+8 {
		t.Fatalf("title starts at %.0f pt, under the app filter bar (98 pt)", float64(titleTop)*scale)
	}
	if !strings.Contains(buildOverlayASS(SlideshowInput{Title: "أرض للبيع"}, 2, 4, 7.4), fmt.Sprintf(",8,80,80,%d,1", titleTop)) {
		t.Fatal("title style does not use titleTop")
	}
	if photoBoxTop < titleTop+240 {
		t.Fatalf("photo (top %d) would overlap a 2-line title starting at %d", photoBoxTop, titleTop)
	}
	if photoBoxTop+photoBoxH > slideshowHeight {
		t.Fatal("photo box runs off the frame")
	}
}

func TestMixedScriptTitle(t *testing.T) {
	got := mixedScriptTitle("قطعة أرض في الفوز Liaison H8 المساحة 400")
	if !strings.Contains(got, `{\fnNoto Sans\fs70}Liaison{\r\blur1}`) || !strings.Contains(got, `{\fnNoto Sans\fs70}H8{\r\blur1}`) {
		t.Fatalf("latin runs not wrapped: %s", got)
	}
	if strings.Contains(got, `}400{`) {
		t.Fatalf("plain numbers must stay in the Arabic font: %s", got)
	}
	if mixedScriptTitle("Terrain H8") != "Terrain H8" {
		t.Fatal("Latin-only titles must be unchanged")
	}
}
