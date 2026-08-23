package users

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	// BannerMaxSize is the max width/height (px) of a processed profile banner.
	// Larger than an avatar because a banner is displayed wide across the top of
	// a profile card, where 512px is visibly soft on a desktop client.
	BannerMaxSize = 1024
	// BannerJPEGQuality is the JPEG quality (1-100) used to encode a banner.
	BannerJPEGQuality = 85
	// MaxBannerBytes is the maximum accepted size of a raw uploaded banner,
	// matching storage.MaxImageSize.
	MaxBannerBytes = 10 * 1024 * 1024
)

// ProcessBannerImage validates, decodes, downscales and re-encodes an uploaded
// banner into a single JPEG.
//
// There is no thumbnail and no square crop, which is the whole difference from
// ProcessAvatarImage: a banner is a wide backdrop with no fixed aspect ratio, so
// cropping it server-side would destroy framing the user chose, and a 64px
// thumbnail of a backdrop is not a thing any client shows. Re-encoding to JPEG
// strips EXIF -- including GPS coordinates, which on a photo somebody uploads as
// a profile backdrop is exactly the metadata that must not survive.
func ProcessBannerImage(data []byte) ([]byte, error) {
	if len(data) > MaxBannerBytes {
		return nil, fmt.Errorf("image too large: %d bytes (max %d)", len(data), MaxBannerBytes)
	}
	if _, err := ValidateImageMagic(data); err != nil {
		return nil, fmt.Errorf("invalid image: %w", err)
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}

	bounds := src.Bounds()
	resized := resizeImage(src, bounds.Dx(), bounds.Dy(), BannerMaxSize)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: BannerJPEGQuality}); err != nil {
		return nil, fmt.Errorf("encode banner: %w", err)
	}
	return buf.Bytes(), nil
}

// SaveBannerFile writes the processed banner under basePath/banners/<userID>/
// with a random filename and returns the path relative to basePath.
//
// The filename is random rather than fixed ("banner.jpg") so that replacing a
// banner produces a new URL. A stable URL would be served stale by every CDN and
// browser cache the old image reached, and the user would report that their
// banner "did not change".
func SaveBannerFile(basePath, userID string, data []byte) (string, error) {
	dir := filepath.Join(basePath, "banners", userID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("create banner dir: %w", err)
	}
	name := uuid.New().String()[:8] + "_banner.jpg"
	if err := writeFile(filepath.Join(dir, name), data); err != nil {
		return "", err
	}
	return filepath.Join("banners", userID, name), nil
}

// DeleteBannerFile best-effort removes a banner file given as a path relative to
// basePath; an empty path is skipped and removal errors are ignored.
func DeleteBannerFile(basePath, rel string) {
	if rel == "" {
		return
	}
	_ = os.Remove(filepath.Join(basePath, rel))
}

// relativeStoragePath converts a stored absolute media URL back into a path
// relative to the storage root, reporting false when the URL does not carry the
// configured base prefix.
//
// The boolean matters: filepath.Join would happily build a plausible-looking
// path from a foreign URL and os.Remove would ignore the miss, so a mismatch
// would delete nothing and report nothing. Callers skip and log instead.
func relativeStoragePath(storageURL, full string) (string, bool) {
	if storageURL == "" || full == "" {
		return "", false
	}
	prefix := strings.TrimSuffix(storageURL, "/") + "/"
	return strings.CutPrefix(full, prefix)
}
