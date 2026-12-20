package videoprocessing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"apartments-clone-server/models"
	"apartments-clone-server/storage"

	"gorm.io/gorm"
)

// ─────────────────────────────────────────────────────────────────────────────
// Admin "Video land generation test": renders a land video from uploaded photos
// with EXACTLY the production pipeline (same text formatting, same music pick,
// same GenerateSlideshowMP4) without creating or touching any listing.
// Jobs live in memory (this instance) and expire after landTestTTL.
// ─────────────────────────────────────────────────────────────────────────────

const (
	landTestTTL     = 2 * time.Hour
	landTestMaxJobs = 30
)

// LandVideoTestParams are the land fields the production job reads.
type LandVideoTestParams struct {
	Title      string  `json:"title"`
	Price      float64 `json:"price"`
	Currency   string  `json:"currency"`
	Area       float64 `json:"area"`
	AreaUnit   string  `json:"area_unit"`
	PlotNumber string  `json:"plot_number"`
	District   string  `json:"district"`
	Region     string  `json:"region"`
	LandType   string  `json:"land_type"`
	CTA        string  `json:"cta"`
	// SecPerSlide 0 = automatic (as in production).
	SecPerSlide float64 `json:"sec_per_slide"`
	// MusicMode: "auto" (production pick for category "land"), "track", "none".
	MusicMode    string `json:"music_mode"`
	MusicTrackID uint   `json:"music_track_id"`
	// Seed stands in for the land id in the production music rotation.
	Seed uint `json:"seed"`
}

// LandVideoTestOverlay is exactly what the renderer received.
type LandVideoTestOverlay struct {
	Title       string  `json:"title"`
	Price       string  `json:"price"`
	Area        string  `json:"area"`
	PlotNumber  string  `json:"plot_number"`
	Location    string  `json:"location"`
	CTA         string  `json:"cta"`
	Images      int     `json:"images"`
	SecPerSlide float64 `json:"sec_per_slide"`
	DurationSec float64 `json:"duration_sec"`
	TitleFont   string  `json:"title_font"`
}

type LandVideoTestJob struct {
	ID         string               `json:"id"`
	Status     string               `json:"status"` // queued | processing | completed | failed
	Step       string               `json:"step"`
	Progress   int                  `json:"progress"`
	Error      string               `json:"error,omitempty"`
	VideoURL   string               `json:"video_url,omitempty"`
	Overlay    LandVideoTestOverlay `json:"overlay"`
	MusicTrack *LandTestMusic       `json:"music_track,omitempty"`
	MusicNote  string               `json:"music_note,omitempty"`
	RenderMs   int64                `json:"render_ms,omitempty"`
	CreatedAt  time.Time            `json:"created_at"`
	FinishedAt *time.Time           `json:"finished_at,omitempty"`
}

type LandTestMusic struct {
	ID       uint   `json:"id"`
	Title    string `json:"title"`
	Category string `json:"category"`
}

var (
	landTestMu   sync.Mutex
	landTestJobs = map[string]*LandVideoTestJob{}
	// One test render at a time so tests never starve real listing jobs.
	landTestSlot = make(chan struct{}, 1)
)

// LandVideoTestAvailable reports whether ffmpeg is usable ("" = available).
func LandVideoTestAvailable() string {
	if ffmpegPath() == "" {
		return slideshowDisabledReason()
	}
	return ""
}

// StartLandVideoTest takes ownership of workDir (deleted when done) and the
// images inside it, and renders asynchronously.
func StartLandVideoTest(db *gorm.DB, p LandVideoTestParams, imagePaths []string, workDir string) *LandVideoTestJob {
	lm := models.Landmark{}
	lm.Title = strings.TrimSpace(p.Title)
	lm.Price = p.Price
	lm.Currency = strings.TrimSpace(p.Currency)
	lm.Area = p.Area
	lm.AreaUnit = strings.TrimSpace(p.AreaUnit)
	lm.PlotNumber = strings.TrimSpace(p.PlotNumber)
	lm.District = strings.TrimSpace(p.District)
	lm.Region = strings.TrimSpace(p.Region)
	lm.LandType = strings.TrimSpace(p.LandType)

	cta := strings.TrimSpace(p.CTA)
	if cta == "" {
		cta = "Découvrir sur Meskeny" // production default
	}
	sec := p.SecPerSlide
	if sec <= 0 {
		sec = autoSecPerSlide(len(imagePaths))
	}
	job := &LandVideoTestJob{
		ID:        randomJobID(),
		Status:    "queued",
		Step:      "Waiting for a free render slot",
		CreatedAt: time.Now(),
		Overlay: LandVideoTestOverlay{
			// Same formatters as EnqueueLandmarkSlideshow.
			Title:       lm.Title,
			Price:       formatPrice(lm.Price, lm.Currency),
			Area:        formatLandmarkArea(lm),
			PlotNumber:  formatLandmarkPlotNumber(lm),
			Location:    formatLandmarkLocation(lm),
			CTA:         cta,
			Images:      len(imagePaths),
			SecPerSlide: sec,
			DurationSec: slideshowTotalSeconds(len(imagePaths), sec),
			TitleFont:   fontFor(lm.Title),
		},
	}
	landTestMu.Lock()
	pruneLandTestsLocked()
	landTestJobs[job.ID] = job
	landTestMu.Unlock()

	go runLandVideoTest(db, job, p, imagePaths, workDir)
	return job
}

// GetLandVideoTest returns a snapshot of the job.
func GetLandVideoTest(id string) (LandVideoTestJob, bool) {
	landTestMu.Lock()
	defer landTestMu.Unlock()
	j, ok := landTestJobs[id]
	if !ok {
		return LandVideoTestJob{}, false
	}
	return *j, true
}

func updateLandTest(job *LandVideoTestJob, fn func(j *LandVideoTestJob)) {
	landTestMu.Lock()
	fn(job)
	landTestMu.Unlock()
}

func runLandVideoTest(db *gorm.DB, job *LandVideoTestJob, p LandVideoTestParams, imagePaths []string, workDir string) {
	defer os.RemoveAll(workDir)
	landTestSlot <- struct{}{}
	defer func() { <-landTestSlot }()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	start := time.Now()
	fail := func(msg string) {
		now := time.Now()
		updateLandTest(job, func(j *LandVideoTestJob) {
			j.Status, j.Error, j.Step, j.FinishedAt = "failed", msg, "Failed", &now
		})
		log.Printf("❌ land video test %s: %s", job.ID, msg)
	}
	step := func(progress int, s string) {
		updateLandTest(job, func(j *LandVideoTestJob) { j.Status, j.Progress, j.Step = "processing", progress, s })
	}

	step(10, "Choosing music")
	musicPath := ""
	var track *models.MusicTrack
	note := ""
	switch strings.ToLower(strings.TrimSpace(p.MusicMode)) {
	case "none":
		note = "Music disabled for this test"
	case "track":
		var t models.MusicTrack
		if err := db.First(&t, p.MusicTrackID).Error; err != nil || strings.TrimSpace(t.FileURL) == "" {
			note = fmt.Sprintf("Track #%d not found or has no file — silent video", p.MusicTrackID)
		} else {
			track = &t
		}
	default: // auto = production behaviour
		seed := p.Seed
		if seed == 0 {
			seed = uint(time.Now().UnixNano() % 1_000_003)
		}
		track = pickMusicTrack(db, "land", seed)
		if track == nil {
			note = "No active track with a file in the music library — production would render a silent video"
		}
	}
	if track != nil {
		ext := strings.ToLower(filepath.Ext(strings.Split(track.FileURL, "?")[0]))
		if ext == "" || len(ext) > 6 {
			ext = ".mp3"
		}
		dest := filepath.Join(workDir, "music"+ext)
		if err := downloadFile(ctx, track.FileURL, dest); err != nil {
			note = fmt.Sprintf("Could not download track #%d (%v) — silent video", track.ID, err)
			track = nil
		} else {
			musicPath = dest
		}
	}
	updateLandTest(job, func(j *LandVideoTestJob) {
		j.MusicNote = note
		if track != nil {
			j.MusicTrack = &LandTestMusic{ID: track.ID, Title: track.Title, Category: track.Category}
		}
	})

	step(30, fmt.Sprintf("Rendering %d photo(s) with ffmpeg", len(imagePaths)))
	ov := job.Overlay
	out := filepath.Join(workDir, "slideshow.mp4")
	if err := GenerateSlideshowMP4(ctx, SlideshowInput{
		ImagePaths:  imagePaths,
		MusicPath:   musicPath,
		OutputPath:  out,
		Title:       ov.Title,
		Location:    ov.Location,
		Area:        ov.Area,
		Price:       ov.Price,
		PlotNumber:  ov.PlotNumber,
		CTA:         ov.CTA,
		SecPerSlide: ov.SecPerSlide,
	}); err != nil {
		fail(err.Error())
		return
	}

	step(85, "Uploading video")
	res := storage.UploadLocalFileObjectKey(out, fmt.Sprintf("admin-tests/land-video/%s.mp4", job.ID), "video/mp4")
	url := strings.TrimSpace(res["url"])
	if url == "" {
		msg := res["error"]
		if msg == "" {
			msg = "upload failed"
		}
		fail(msg)
		return
	}
	now := time.Now()
	updateLandTest(job, func(j *LandVideoTestJob) {
		j.Status, j.Progress, j.Step, j.VideoURL = "completed", 100, "Done", url
		j.RenderMs = time.Since(start).Milliseconds()
		j.FinishedAt = &now
	})
	log.Printf("✅ land video test %s → %s (%s)", job.ID, url, time.Since(start).Round(time.Millisecond))
}

func pruneLandTestsLocked() {
	cutoff := time.Now().Add(-landTestTTL)
	for id, j := range landTestJobs {
		if j.CreatedAt.Before(cutoff) && j.Status != "processing" && j.Status != "queued" {
			delete(landTestJobs, id)
		}
	}
	if len(landTestJobs) < landTestMaxJobs {
		return
	}
	ids := make([]string, 0, len(landTestJobs))
	for id := range landTestJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool { return landTestJobs[ids[a]].CreatedAt.Before(landTestJobs[ids[b]].CreatedAt) })
	for _, id := range ids[:len(ids)-landTestMaxJobs+1] {
		if s := landTestJobs[id].Status; s != "processing" && s != "queued" {
			delete(landTestJobs, id)
		}
	}
}

func randomJobID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
