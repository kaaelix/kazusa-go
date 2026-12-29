package sentpictures

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/models"
)

func TestSentPicturesFullAndHTTP(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	dir := t.TempDir()
	ref, ok, err := KeepSentPicture(png, "image/png", dir)
	if err != nil || !ok || ref.Ext != "png" {
		t.Fatalf("expected png kept, got ref=%+v ok=%v err=%v", ref, ok, err)
	}
	parsed, ok := ParseSentPictureName(SentPictureName(ref))
	if !ok || parsed != ref {
		t.Fatalf("parse mismatch: %+v vs %+v", parsed, ref)
	}
	if !strings.HasPrefix(SentPictureURL(ref), "/kazusa/sent-picture?id=") {
		t.Fatalf("unexpected url: %s", SentPictureURL(ref))
	}
	if got := PlainDescription("# Title\n- **bold** `code` line"); got != "Title bold code line" {
		t.Fatalf("unexpected plain description: %q", got)
	}
	if got := FormatDescribePrompt("Look closely.", "Caption: {caption}", "my cat"); got != "Look closely.\n\nCaption: my cat" {
		t.Fatalf("unexpected prompt: %q", got)
	}

	opts := []models.PictureModel{
		{Ref: "openai/gpt-4o", Provider: "openai", ID: "gpt-4o", Name: "GPT-4o", Available: true},
		{Ref: "anthropic/claude", Provider: "anthropic", ID: "claude", Name: "Claude", Available: false},
	}
	cur, conf := PictureModelFor(opts, ModelOff, "openai/gpt-4o", nil, nil)
	if cur != nil || conf == nil || conf.Ref != "openai/gpt-4o" {
		t.Fatalf("expected off current + configured openai/gpt-4o, got cur=%+v conf=%+v", cur, conf)
	}

	picked := ""
	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{
		Dir:        dir,
		Options:    func(bool) []models.PictureModel { return opts },
		GetPicked:  func() string { return picked },
		SetPicked:  func(r string) error { picked = r; return nil },
		WorldModel: func() string { return "openai/gpt-4o" },
	})

	req := httptest.NewRequest("POST", "/kazusa/sent-picture/upload", bytes.NewReader(png))
	req.Header.Set("Content-Type", "image/png")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var up map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &up)
	if up["id"] != SentPictureName(ref) {
		t.Fatalf("unexpected upload id: %+v", up)
	}

	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest("GET", SentPictureURL(ref), nil))
	if getRec.Code != 200 || getRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("serve failed: %d %s", getRec.Code, getRec.Header().Get("Content-Type"))
	}

	selRec := httptest.NewRecorder()
	mux.ServeHTTP(selRec, httptest.NewRequest("POST", "/kazusa/models/picture/select", strings.NewReader(`{"ref":"anthropic/claude"}`)))
	if selRec.Code != 409 {
		t.Fatalf("expected 409 for unavailable model, got %d", selRec.Code)
	}
}
