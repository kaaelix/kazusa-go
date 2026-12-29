package httphelper

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHTTPHelpers(t *testing.T) {
	if _, err := ReadBytes(bytes.NewBufferString("123456"), 4); err != ErrTooLarge {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer secret-tok")
	if !CheckAuth(req, "secret-tok") || CheckAuth(req, "wrong") {
		t.Fatalf("CheckAuth mismatch")
	}
	f := filepath.Join(t.TempDir(), "a.png")
	_ = os.WriteFile(f, []byte("pngdata"), 0o644)
	rec := httptest.NewRecorder()
	if !SendPicture(rec, f, "image/png") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("SendPicture failed: %+v", rec.Header())
	}
}
