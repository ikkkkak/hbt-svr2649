package routes

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"apartments-clone-server/services/videoprocessing"
	"apartments-clone-server/storage"

	"github.com/kataras/iris/v12"
)

const (
	landTestMaxImages     = 10
	landTestMaxImageBytes = 20 << 20 // 20 MB per photo
)

// AdminStartLandVideoTest — POST /api/admin/land-video-test (multipart)
//
// Fields: images (1–10 files) + the land fields the production job reads:
// title, price, currency, area, area_unit, plot_number, district, region,
// land_type, cta, sec_per_slide, music_mode (auto|track|none), music_track_id, seed.
// Renders with the SAME pipeline as real land listings; nothing is saved to
// any listing. Returns the job; poll GET /api/admin/land-video-test/{id}.
func AdminStartLandVideoTest(ctx iris.Context) {
	if reason := videoprocessing.LandVideoTestAvailable(); reason != "" {
		ctx.StopWithJSON(http.StatusServiceUnavailable, iris.Map{"error": "Video rendering unavailable on this server: " + reason})
		return
	}
	if err := ctx.Request().ParseMultipartForm(32 << 20); err != nil {
		ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": "Expected multipart form data: " + err.Error()})
		return
	}
	form := ctx.Request().MultipartForm
	files := form.File["images"]
	if len(files) == 0 {
		ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": "Upload at least one photo (field \"images\")."})
		return
	}
	if len(files) > landTestMaxImages {
		ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": fmt.Sprintf("At most %d photos.", landTestMaxImages)})
		return
	}

	workDir, err := os.MkdirTemp("", "landvideotest_")
	if err != nil {
		ctx.StopWithJSON(http.StatusInternalServerError, iris.Map{"error": "Could not create work folder."})
		return
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(workDir)
		}
	}()

	images := make([]string, 0, len(files))
	for i, fh := range files {
		if fh.Size > landTestMaxImageBytes {
			ctx.StopWithJSON(http.StatusRequestEntityTooLarge, iris.Map{"error": fmt.Sprintf("%s is larger than 20 MB.", fh.Filename)})
			return
		}
		ct := strings.ToLower(fh.Header.Get("Content-Type"))
		ext := strings.ToLower(filepath.Ext(fh.Filename))
		okExt := ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" || ext == ".heic" || ext == ".avif"
		if !strings.HasPrefix(ct, "image/") && !okExt {
			ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": fmt.Sprintf("%s is not an image.", fh.Filename)})
			return
		}
		if !okExt {
			ext = ".jpg"
		}
		src, err := fh.Open()
		if err != nil {
			ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": "Could not read " + fh.Filename})
			return
		}
		dest := filepath.Join(workDir, fmt.Sprintf("img_%03d%s", i, ext))
		out, err := os.Create(dest)
		if err == nil {
			_, err = io.Copy(out, io.LimitReader(src, landTestMaxImageBytes))
			out.Close()
		}
		src.Close()
		if err != nil {
			ctx.StopWithJSON(http.StatusInternalServerError, iris.Map{"error": "Could not save " + fh.Filename})
			return
		}
		images = append(images, dest)
	}

	val := func(k string) string { return strings.TrimSpace(ctx.Request().FormValue(k)) }
	num := func(k string) float64 {
		f, _ := strconv.ParseFloat(strings.ReplaceAll(val(k), ",", "."), 64)
		if f < 0 {
			return 0
		}
		return f
	}
	uintVal := func(k string) uint {
		n, _ := strconv.ParseUint(val(k), 10, 64)
		return uint(n)
	}
	sec := num("sec_per_slide")
	if sec != 0 && (sec < 1.5 || sec > 12) {
		ctx.StopWithJSON(http.StatusBadRequest, iris.Map{"error": "Seconds per photo must be between 1.5 and 12 (or empty for automatic)."})
		return
	}

	params := videoprocessing.LandVideoTestParams{
		Title:        val("title"),
		Price:        num("price"),
		Currency:     val("currency"),
		Area:         num("area"),
		AreaUnit:     val("area_unit"),
		PlotNumber:   val("plot_number"),
		District:     val("district"),
		Region:       val("region"),
		LandType:     val("land_type"),
		CTA:          val("cta"),
		SecPerSlide:  sec,
		MusicMode:    val("music_mode"),
		MusicTrackID: uintVal("music_track_id"),
		Seed:         uintVal("seed"),
	}
	job := videoprocessing.StartLandVideoTest(storage.DB, params, images, workDir)
	cleanup = false // the job owns workDir now
	ctx.StatusCode(http.StatusAccepted)
	ctx.JSON(iris.Map{"data": job})
}

// AdminGetLandVideoTest — GET /api/admin/land-video-test/{id}
func AdminGetLandVideoTest(ctx iris.Context) {
	job, ok := videoprocessing.GetLandVideoTest(ctx.Params().Get("id"))
	if !ok {
		ctx.StopWithJSON(http.StatusNotFound, iris.Map{"error": "Test not found (it expired or the server restarted)."})
		return
	}
	ctx.JSON(iris.Map{"data": job})
}
