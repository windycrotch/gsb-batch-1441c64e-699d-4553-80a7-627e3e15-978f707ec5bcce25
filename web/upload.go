package web

import (
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/deemkeen/stegodon/db"
	"github.com/deemkeen/stegodon/domain"
	"github.com/deemkeen/stegodon/util"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/image/draw"
)

const (
	maxUploadSize  = 2 * 1024 * 1024 // 2MB
	maxAvatarSize  = 400             // Max dimension for avatars
	avatarsDirName = "avatars"

	// uploadClaimStaleAfter bounds how long a processing claim may block a
	// retry. The request body is capped at 2MB and every in-process failure
	// releases the claim explicitly; this only reclaims claims from a crashed
	// process.
	uploadClaimStaleAfter = 5 * time.Minute
)

// AvatarUploadStore is the database surface used by the avatar upload flow.
// *db.DB satisfies it; tests supply an isolated file database or wrappers that
// inject failures.
type AvatarUploadStore interface {
	ValidateUploadToken(token string) (uuid.UUID, string, error)
	ClaimUploadToken(token string, staleAfter time.Duration) (*db.UploadTokenClaim, error)
	ReleaseUploadToken(claim *db.UploadTokenClaim) error
	CompleteAvatarUpload(claim *db.UploadTokenClaim, accountID uuid.UUID, avatarURL string) error
	ReadAccById(id uuid.UUID) (error, *domain.Account)
	ReadAvatarURLs() ([]string, error)
}

// avatarStoreFactory returns the store for a request. It is a seam so tests can
// point the handlers at an isolated database; production uses the singleton.
var avatarStoreFactory = func() AvatarUploadStore { return db.GetDB() }

// avatarDirResolver returns the directory avatar files are written to and
// served from. Tests override it with a temp directory.
var avatarDirResolver = getAvatarsDir

// encodeAvatarPNG encodes the resized avatar as PNG. It is a seam for
// failure-injection tests; production uses image/png directly.
var encodeAvatarPNG = func(w io.Writer, img image.Image) error {
	return png.Encode(w, img)
}

// getAvatarsDir returns the path to the avatars directory
func getAvatarsDir() (string, error) {
	configDir, err := util.GetConfigDir()
	if err != nil {
		return "", err
	}
	avatarsDir := filepath.Join(configDir, avatarsDirName)

	// Create directory if it doesn't exist (only the stegodon process reads it)
	if err := util.EnsurePrivateDir(avatarsDir); err != nil {
		return "", err
	}

	return avatarsDir, nil
}

// HandleUploadForm shows the upload form for a valid token
func HandleUploadForm(c *gin.Context, conf *util.AppConfig) {
	token := c.Param("token")

	database := avatarStoreFactory()
	accountId, tokenType, err := database.ValidateUploadToken(token)
	if err != nil {
		slog.Warn("Invalid upload token", "error", err)
		c.HTML(400, "upload.html", gin.H{
			"Error": "Invalid or expired upload link. Please generate a new one from the TUI.",
		})
		return
	}

	// Get account info for display
	err, account := database.ReadAccById(accountId)
	if err != nil || account == nil {
		slog.Warn("Account not found for upload token", "error", err)
		c.HTML(400, "upload.html", gin.H{
			"Error": "Account not found.",
		})
		return
	}

	c.HTML(200, "upload.html", gin.H{
		"Username":  account.Username,
		"TokenType": tokenType,
		"Token":     token,
	})
}

// renderUploadError renders the upload page with an error while preserving the
// form context fields used by the template.
func renderUploadError(c *gin.Context, status int, username, tokenType, token, message string) {
	c.HTML(status, "upload.html", gin.H{
		"Username":  username,
		"TokenType": tokenType,
		"Token":     token,
		"Error":     message,
	})
}

// HandleUploadSubmit processes the uploaded file.
//
// The token is atomically claimed before any upload bytes are read: exactly
// one concurrent submission can own a token at a time. The image is decoded,
// resized and fully encoded into a hidden staging file, then atomically
// renamed to a new unique filename. Only after the file is complete is the
// account's avatar_url switched and the token permanently deleted, in one
// database transaction. Any failure before that commit rolls the new file
// back and releases the claim, so the original link remains usable and no
// unreferenced file is left behind.
func HandleUploadSubmit(c *gin.Context, conf *util.AppConfig) {
	token := c.Param("token")

	database := avatarStoreFactory()

	// 1. Atomically occupy the token. Concurrent submissions lose here and
	//    never touch the request body processing, filesystem or account.
	claim, err := database.ClaimUploadToken(token, uploadClaimStaleAfter)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrUploadTokenBusy):
			slog.Warn("Upload token is already being processed by another submission")
			renderUploadError(c, http.StatusBadRequest, "", "", token,
				"This upload link is invalid or expired, has already been used, or another submission is "+
					"currently processing it. Please wait for the current upload to finish; if that attempt fails "+
					"you can resubmit with the same link, or generate a new link from the TUI.")
		case errors.Is(err, db.ErrUploadTokenInvalid):
			slog.Warn("Invalid upload token on submit", "error", err)
			c.HTML(http.StatusBadRequest, "upload.html", gin.H{
				"Error": "Invalid or expired upload link. Please generate a new one from the TUI.",
			})
		default:
			slog.Error("Failed to claim upload token", "error", err)
			renderUploadError(c, http.StatusInternalServerError, "", "", token,
				"Server error. Please try again later.")
		}
		return
	}

	// Release the claim on every path that does not reach the success commit.
	committed := false
	defer func() {
		if !committed {
			if releaseErr := database.ReleaseUploadToken(claim); releaseErr != nil {
				slog.Error("Failed to release upload token claim", "error", releaseErr)
			}
		}
	}()

	// 2. Get account info for display and ownership checks.
	accountErr, account := database.ReadAccById(claim.AccountID)
	if accountErr != nil || account == nil {
		slog.Warn("Account not found for upload", "error", accountErr)
		renderUploadError(c, http.StatusBadRequest, "", claim.TokenType, token, "Account not found.")
		return
	}
	username := account.Username
	tokenType := claim.TokenType

	// 3. Limit request body size and get the uploaded file (unchanged checks).
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxUploadSize)

	file, header, err := c.Request.FormFile("avatar")
	if err != nil {
		slog.Warn("Failed to get uploaded file", "error", err)
		renderUploadError(c, http.StatusBadRequest, username, tokenType, token,
			"Please select a file to upload.")
		return
	}
	defer file.Close()

	// Check file size
	if header.Size > maxUploadSize {
		renderUploadError(c, http.StatusBadRequest, username, tokenType, token,
			"File too large. Maximum size is 2MB.")
		return
	}

	// Detect content type from file content (not just header)
	buffer := make([]byte, 512)
	_, err = file.Read(buffer)
	if err != nil && err != io.EOF {
		slog.Warn("Failed to read file for type detection", "error", err)
		renderUploadError(c, http.StatusBadRequest, username, tokenType, token,
			"Failed to process uploaded file.")
		return
	}

	// Reset file position
	file.Seek(0, 0)

	contentType := http.DetectContentType(buffer)
	if !isAllowedImageType(contentType) {
		renderUploadError(c, http.StatusBadRequest, username, tokenType, token,
			"Invalid file type. Only PNG, JPEG, GIF, and WebP images are allowed.")
		return
	}

	// Decode the image
	img, format, err := image.Decode(file)
	if err != nil {
		slog.Warn("Failed to decode image", "error", err)
		renderUploadError(c, http.StatusBadRequest, username, tokenType, token,
			"Failed to decode image. Please upload a valid image file.")
		return
	}

	slog.Debug("Uploaded image decoded", "format", format, "width", img.Bounds().Dx(), "height", img.Bounds().Dy())

	// Resize image if needed
	resized := resizeImage(img, maxAvatarSize)

	// 4. Resolve the avatar directory.
	avatarsDir, err := avatarDirResolver()
	if err != nil {
		slog.Error("Failed to get avatars directory", "error", err)
		renderUploadError(c, http.StatusInternalServerError, username, tokenType, token,
			"Server error. Please try again later.")
		return
	}

	// 5. Encode the complete image into a hidden staging file in the same
	//    directory. The staging name is not a valid /avatars filename, so
	//    ServeAvatar can never expose a half-written image.
	stagingPath, err := writeStagedAvatar(avatarsDir, resized)
	if err != nil {
		slog.Error("Failed to encode avatar as PNG", "error", err)
		renderUploadError(c, http.StatusInternalServerError, username, tokenType, token,
			"Server error. Please try again later.")
		return
	}

	// Each successful upload gets a fresh unique filename. The account's
	// avatar URL is the single reference that publishes it; keeping a new name
	// means readers of the previous URL keep seeing the complete old avatar
	// until the commit switches the pointer.
	newFilename := uuid.NewString() + ".png"
	finalPath := filepath.Join(avatarsDir, newFilename)

	if err := os.Rename(stagingPath, finalPath); err != nil {
		slog.Error("Failed to publish avatar file", "error", err)
		_ = os.Remove(stagingPath)
		renderUploadError(c, http.StatusInternalServerError, username, tokenType, token,
			"Server error. Please try again later.")
		return
	}

	newAvatarURL := "/avatars/" + newFilename

	// 6. Commit the file/URL switch and the token void together.
	if err := database.CompleteAvatarUpload(claim, account.Id, newAvatarURL); err != nil {
		slog.Error("Failed to update avatar URL in database", "error", err)
		// The new file is not referenced by any account yet: remove it so no
		// orphan remains. The deferred claim release restores the token.
		if removeErr := os.Remove(finalPath); removeErr != nil && !os.IsNotExist(removeErr) {
			slog.Error("Failed to remove rolled-back avatar file", "path", finalPath, "error", removeErr)
		}
		renderUploadError(c, http.StatusInternalServerError, username, tokenType, token,
			"Server error. Please try again later.")
		return
	}
	committed = true

	// 7. Garbage-collect the previous avatar and any unreferenced files so the
	//    avatar directory only contains files referenced by an account. This
	//    is best-effort after the visible commit; failures are logged.
	cleanupUnreferencedAvatars(avatarsDir, account.AvatarURL, database)

	slog.Info("Avatar uploaded successfully", "username", account.Username)

	c.HTML(http.StatusOK, "upload.html", gin.H{
		"Username": account.Username,
		"Success":  "Avatar uploaded successfully! You can close this page.",
	})
}

// writeStagedAvatar encodes img as PNG into a temporary file inside dir and
// returns its path. The file is fully encoded, synced and closed before the
// function returns, so the caller can rename it atomically into the final
// name. Any failure removes the partial staging file.
func writeStagedAvatar(dir string, img image.Image) (string, error) {
	tmp, err := os.CreateTemp(dir, ".avatar-staging-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()

	encodeErr := encodeAvatarPNG(tmp, img)
	if encodeErr == nil {
		encodeErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if encodeErr != nil {
		_ = os.Remove(tmpPath)
		return "", encodeErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return "", closeErr
	}
	return tmpPath, nil
}

// avatarURLBasename extracts the filename referenced by a local /avatars/ URL.
// Remote URLs or malformed values yield an empty string.
func avatarURLBasename(avatarURL string) string {
	const prefix = "/avatars/"
	if !strings.HasPrefix(avatarURL, prefix) {
		return ""
	}
	name := filepath.Base(strings.TrimPrefix(avatarURL, prefix))
	if name == "." || name == ".." || name == string(filepath.Separator) {
		return ""
	}
	return name
}

// removeAvatarURLFile removes the file backing a previous avatar URL from the
// given directory. Only well-formed avatar filenames are touched.
func removeAvatarURLFile(dir, avatarURL string) {
	name := avatarURLBasename(avatarURL)
	if name == "" || !isValidAvatarFilename(name) {
		return
	}
	path := filepath.Join(dir, name)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Error("Failed to remove previous avatar file", "path", path, "error", err)
	}
}

// isStagingArtifact reports whether name is a temporary upload artifact that
// must never be referenced by an account.
func isStagingArtifact(name string) bool {
	return strings.HasPrefix(name, ".avatar-staging-") || strings.HasSuffix(name, ".tmp")
}

// reconcileAvatarDirectory removes every regular file in dir that is not in
// the referenced set. Staging/temp artifacts are always removed. It returns the
// number of files removed.
func reconcileAvatarDirectory(dir string, referenced map[string]struct{}) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()

		if isStagingArtifact(name) {
			if err := os.Remove(filepath.Join(dir, name)); err == nil {
				removed++
			} else if !os.IsNotExist(err) {
				slog.Warn("Failed to remove staging artifact", "file", name, "error", err)
			}
			continue
		}

		if _, ok := referenced[name]; ok {
			continue
		}

		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("Failed to remove unreferenced avatar file", "file", name, "error", err)
			}
			continue
		}
		removed++
		slog.Info("Removed unreferenced avatar file", "file", name)
	}
	return removed, nil
}

// cleanupUnreferencedAvatars removes the avatar replaced by the just-committed
// upload and sweeps the directory for any other files no account references.
func cleanupUnreferencedAvatars(dir, previousAvatarURL string, store AvatarUploadStore) {
	removeAvatarURLFile(dir, previousAvatarURL)

	urls, err := store.ReadAvatarURLs()
	if err != nil {
		slog.Warn("Could not read avatar references for cleanup", "error", err)
		return
	}

	referenced := make(map[string]struct{}, len(urls))
	for _, avatarURL := range urls {
		if name := avatarURLBasename(avatarURL); name != "" {
			referenced[name] = struct{}{}
		}
	}

	if removed, err := reconcileAvatarDirectory(dir, referenced); err != nil {
		slog.Warn("Avatar directory reconciliation failed", "error", err)
	} else if removed > 0 {
		slog.Info("Avatar directory cleanup removed files", "count", removed)
	}
}

// CleanupOrphanedAvatars reconciles the avatar directory with the avatar URLs
// referenced by accounts. It runs once at startup to remove files left behind
// by interrupted writes, crashed processes or older versions that wrote
// directly to the final path. Failures are logged and never block startup.
func CleanupOrphanedAvatars() {
	dir, err := avatarDirResolver()
	if err != nil {
		slog.Warn("Startup avatar cleanup: cannot resolve avatars directory", "error", err)
		return
	}

	store := avatarStoreFactory()
	urls, err := store.ReadAvatarURLs()
	if err != nil {
		slog.Warn("Startup avatar cleanup: cannot read avatar references", "error", err)
		return
	}

	referenced := make(map[string]struct{}, len(urls))
	for _, avatarURL := range urls {
		if name := avatarURLBasename(avatarURL); name != "" {
			referenced[name] = struct{}{}
		}
	}

	if removed, err := reconcileAvatarDirectory(dir, referenced); err != nil {
		slog.Warn("Startup avatar cleanup failed", "error", err)
	} else if removed > 0 {
		slog.Info("Startup avatar cleanup removed unreferenced files", "count", removed)
	}
}

// isAllowedImageType checks if the content type is an allowed image type
func isAllowedImageType(contentType string) bool {
	allowed := []string{
		"image/png",
		"image/jpeg",
		"image/gif",
		"image/webp",
	}
	for _, t := range allowed {
		if strings.HasPrefix(contentType, t) {
			return true
		}
	}
	return false
}

// resizeImage resizes an image to fit within maxSize while maintaining aspect ratio
func resizeImage(img image.Image, maxSize int) image.Image {
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()

	// If image is already small enough, return as is
	if width <= maxSize && height <= maxSize {
		return img
	}

	// Calculate new dimensions maintaining aspect ratio
	var newWidth, newHeight int
	if width > height {
		newWidth = maxSize
		newHeight = (height * maxSize) / width
	} else {
		newHeight = maxSize
		newWidth = (width * maxSize) / height
	}

	// Create a new RGBA image for the resized result
	dst := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))

	// Use high-quality resampling
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)

	return dst
}

// ServeAvatar serves avatar images from the avatars directory
func ServeAvatar(c *gin.Context, conf *util.AppConfig) {
	filename := c.Param("filename")

	// Security: only allow specific filename patterns
	if !isValidAvatarFilename(filename) {
		c.Status(404)
		return
	}

	avatarsDir, err := avatarDirResolver()
	if err != nil {
		c.Status(500)
		return
	}

	avatarPath := filepath.Join(avatarsDir, filename)

	// Check if file exists and get modification time
	fileInfo, err := os.Stat(avatarPath)
	if os.IsNotExist(err) {
		c.Status(404)
		return
	}
	if err != nil {
		c.Status(500)
		return
	}

	// Generate ETag based on modification time and size
	modTime := fileInfo.ModTime()
	etag := fmt.Sprintf(`"%x-%x"`, modTime.Unix(), fileInfo.Size())

	// Check If-None-Match header for cache validation
	if match := c.GetHeader("If-None-Match"); match == etag {
		c.Status(304) // Not Modified
		return
	}

	// Determine content type
	contentType := "image/png"
	if strings.HasSuffix(filename, ".jpg") || strings.HasSuffix(filename, ".jpeg") {
		contentType = "image/jpeg"
	} else if strings.HasSuffix(filename, ".gif") {
		contentType = "image/gif"
	}

	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-cache") // Always revalidate with server
	c.Header("ETag", etag)
	c.Header("Last-Modified", modTime.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"))
	c.File(avatarPath)
}

// isValidAvatarFilename checks if the filename is a valid avatar filename
func isValidAvatarFilename(filename string) bool {
	// Must be a UUID followed by .png, .jpg, .jpeg, or .gif
	validExtensions := []string{".png", ".jpg", ".jpeg", ".gif"}
	hasValidExt := false
	for _, ext := range validExtensions {
		if strings.HasSuffix(filename, ext) {
			hasValidExt = true
			break
		}
	}
	if !hasValidExt {
		return false
	}

	// Extract the UUID part and validate
	baseName := filename
	for _, ext := range validExtensions {
		baseName = strings.TrimSuffix(baseName, ext)
	}

	// Simple UUID validation (36 chars with hyphens)
	if len(baseName) != 36 {
		return false
	}

	// Check format: xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
	parts := strings.Split(baseName, "-")
	if len(parts) != 5 {
		return false
	}
	expectedLengths := []int{8, 4, 4, 4, 12}
	for i, part := range parts {
		if len(part) != expectedLengths[i] {
			return false
		}
		// Check that it's hex
		for _, c := range part {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}

	return true
}

// Register image format decoders
func init() {
	// PNG and JPEG are registered by default
	// GIF needs explicit import for decode
	image.RegisterFormat("gif", "GIF8", gif.Decode, gif.DecodeConfig)
	image.RegisterFormat("jpeg", "\xff\xd8", jpeg.Decode, jpeg.DecodeConfig)
}
