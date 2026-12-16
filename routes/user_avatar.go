package routes

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"apartments-clone-server/models"
	"apartments-clone-server/storage"

	"github.com/kataras/iris/v12"
)

// maxAvatarBase64Len bounds the request (~7.5 MB image once decoded).
const maxAvatarBase64Len = 10 << 20

// UpdateUserAvatar — PUT /api/user/avatar { "image": "<base64 or data URL>" }
//
// Changes ONLY the signed-in user's profile photo (users.avatar_url and, when it
// exists, user_profiles.avatar_url). Unlike the full profile saves it never
// touches name, bio or other fields. Any signed-in user can call it.
func UpdateUserAvatar(ctx iris.Context) {
	userID, _ := ctx.Values().Get("userID").(uint)
	if userID == 0 {
		ctx.StatusCode(http.StatusUnauthorized)
		ctx.JSON(iris.Map{"error": "Please sign in to change your photo."})
		return
	}

	var input struct {
		Image string `json:"image"`
	}
	if err := ctx.ReadJSON(&input); err != nil || strings.TrimSpace(input.Image) == "" {
		ctx.StatusCode(http.StatusBadRequest)
		ctx.JSON(iris.Map{"error": "No image received."})
		return
	}
	if len(input.Image) > maxAvatarBase64Len {
		ctx.StatusCode(http.StatusRequestEntityTooLarge)
		ctx.JSON(iris.Map{"error": "This photo is too large. Please choose a smaller one."})
		return
	}

	publicID := fmt.Sprintf("profiles/%d/avatar_%d", userID, time.Now().UnixMilli())
	urlMap := storage.UploadBase64Image(input.Image, publicID)
	avatarURL := ""
	if urlMap != nil {
		avatarURL = strings.TrimSpace(urlMap["url"])
	}
	// Never store raw base64 as a URL: fail loudly instead.
	if !strings.HasPrefix(avatarURL, "http") {
		ctx.StatusCode(http.StatusBadGateway)
		ctx.JSON(iris.Map{"error": "Upload failed. Please try again."})
		return
	}

	if err := storage.DB.Model(&models.User{}).Where("id = ?", userID).
		Update("avatar_url", avatarURL).Error; err != nil {
		ctx.StatusCode(http.StatusInternalServerError)
		ctx.JSON(iris.Map{"error": "Could not save your photo. Please try again."})
		return
	}
	// Keep the extended profile in step (it is preferred when both exist).
	_ = storage.DB.Model(&models.UserProfile{}).Where("user_id = ?", userID).
		Update("avatar_url", avatarURL).Error

	ctx.JSON(iris.Map{"success": true, "avatarURL": avatarURL})
}
