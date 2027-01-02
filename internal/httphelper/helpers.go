package httphelper

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const TextBodyBytes = 8_000_000

var ErrTooLarge = errors.New("too large")

// ReadBytes reads up to `limit` bytes from r, returning ErrTooLarge if exceeded (`http/helpers.ts`).
func ReadBytes(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}

func ReadJSONBody(r *http.Request, out any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 256_000
	}
	data, err := ReadBytes(r.Body, maxBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// ReadJSONBodyWithTimeout applies a 10s read deadline (`http/helpers.ts`) before reading JSON.
func ReadJSONBodyWithTimeout(w http.ResponseWriter, r *http.Request, out any, maxBytes int64) error {
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetReadDeadline(time.Now().Add(10 * time.Second))
	}
	return ReadJSONBody(r, out, maxBytes)
}

func SendJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// CheckAuth validates Bearer token in constant time (`http/helpers.ts`).
func CheckAuth(r *http.Request, expectedToken string) bool {
	if expectedToken == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	actual := strings.TrimSpace(auth[7:])
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expectedToken)) == 1
}

var rasterExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true, ".avif": true,
}

// SendPicture streams a local raster picture with immutable cache and nosniff (`http/picture.ts`).
// Follows symlinks and verifies the resolved target is a regular raster image (`pictures.ts:32-44`).
func SendPicture(w http.ResponseWriter, filePath, contentType string) bool {
	return sendPictureWithCache(w, filePath, contentType, "public, max-age=31536000, immutable")
}

// SendPicturePrivate streams a private user-uploaded picture with `Cache-Control: private` (`sent-pictures/register.ts:220`).
func SendPicturePrivate(w http.ResponseWriter, filePath, contentType string) bool {
	return sendPictureWithCache(w, filePath, contentType, "private, max-age=31536000, immutable")
}

func sendPictureWithCache(w http.ResponseWriter, filePath, contentType, cacheControl string) bool {
	resolved, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return false
	}
	if !rasterExts[strings.ToLower(filepath.Ext(resolved))] {
		return false
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(resolved)
	if err != nil {
		return false
	}
	defer f.Close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	_, _ = io.Copy(w, f)
	return true
}

// SendPictureBytes streams in-memory rendered picture bytes with immutable cache and nosniff.
func SendPictureBytes(w http.ResponseWriter, data []byte, contentType string) bool {
	if len(data) == 0 {
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	_, _ = w.Write(data)
	return true
}
