package routes

import (
	"github.com/kataras/iris/v12"
)

// App release manifest — the single source of truth the mobile app polls to
// decide whether to show the "update available" card.
//
// HOW TO USE:
//   - When you publish a NEW build to the App Store / Play Store, bump
//     AppLatestVersion to that build's version (must match app.json "version").
//     Every user on an older version then sees the update card.
//   - Only bump AppMinSupportedVersion when you need to FORCE users off an old
//     build (e.g. a breaking API change): users below it get a blocking prompt
//     they can't dismiss.
//   - Fill AppStoreURL with the real App Store id once the iOS app is live.
const (
	AppLatestVersion       = "1.5.0"
	AppMinSupportedVersion = "1.0.0"
	// "Meskeny - مسكني", App Store id 6753808629 (bundle com.jeremypersing.apartmentsclone).
	AppStoreURL  = "https://apps.apple.com/app/id6753808629"
	PlayStoreURL = "https://play.google.com/store/apps/details?id=com.jeremypersing.apartmentsclone"
)

// GetAppVersion — public. The client reads its own installed version and
// compares it against latest_version / min_supported_version.
//
// GET /api/app/version
func GetAppVersion(ctx iris.Context) {
	ctx.Header("Cache-Control", "public, max-age=300")
	ctx.JSON(iris.Map{
		"latest_version":        AppLatestVersion,
		"min_supported_version": AppMinSupportedVersion,
		"ios_url":               AppStoreURL,
		"android_url":           PlayStoreURL,
		"notes":                 "Faster search, the new cadastre map, and reliability fixes.",
	})
}
