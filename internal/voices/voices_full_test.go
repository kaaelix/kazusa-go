package voices

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVoicesFullProfilesAndSpeechCpp(t *testing.T) {
	if id, ok := VoiceIDIn("https://elevenlabs.io/app/voice-library?voiceId=ABCDEFGHIJ0123456789"); !ok || id != "ABCDEFGHIJ0123456789" {
		t.Fatalf("unexpected VoiceIDIn elevenlabs: %q %v", id, ok)
	}
	if id, ok := VoiceIDIn("https://fish.audio/m/0123456789abcdef0123456789abcdef"); !ok || id != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected VoiceIDIn fish: %q %v", id, ok)
	}
	if LibraryOf("elevenlabs/v3") != ElevenLabsLibURL {
		t.Fatal("unexpected LibraryOf")
	}

	wav := make([]byte, 56)
	copy(wav[0:4], "RIFF")
	copy(wav[8:12], "WAVE")
	binary.LittleEndian.PutUint32(wav[28:32], 10) // byte rate
	copy(wav[12:16], "data")
	binary.LittleEndian.PutUint32(wav[16:20], 20)
	if !IsWave(wav) || WaveSeconds(wav) != 2 {
		t.Fatalf("unexpected wave check: isWave=%v sec=%v", IsWave(wav), WaveSeconds(wav))
	}

	ws := t.TempDir()
	_ = SaveVoiceStyle(ws, "warm, calm")
	_ = PickVoice(ws, "elevenlabs", CharacterVoice{ID: "v1", Source: "preset"})
	_ = SaveRecording(ws, wav, RecordingMeta{Source: "recording"})
	vf, ver := ReadVoiceProfile(ws)
	if vf.Style != "warm, calm" || ver == "" {
		t.Fatalf("unexpected profile: %+v ver=%q", vf, ver)
	}
	if c := SpeakingCue("warm", "preset", "happy-smile", false); c != "[warm, happy smile]" {
		t.Fatalf("unexpected preset cue: %q", c)
	}
	if c := SpeakingCue("warm", "recording", "shy", true); c != "<shy>" {
		t.Fatalf("unexpected recording cue: %q", c)
	}
	_ = RemoveVoice(ws, "elevenlabs", true)
	vf2, _ := ReadVoiceProfile(ws)
	if _, ok := vf2.Voices["elevenlabs"]; ok {
		t.Fatal("expected preset removed first")
	}

	opts := TakenOptions(HeldModel{Options: []string{"speed"}}, map[string]any{"speed": 1.1, "pitch": 2})
	if len(opts) != 1 || opts["speed"] != 1.1 {
		t.Fatalf("unexpected TakenOptions: %+v", opts)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"catalog": map[string]any{
				"models": []any{
					map[string]any{"name": "irodori", "task": "synthesis", "voice_files": true, "files": []any{map[string]any{"fetched": true}}},
				},
			},
		})
	}))
	defer srv.Close()
	cats, _, err := ReadSpeechCpp(t.Context(), srv.URL, "", srv.Client())
	if err != nil || len(cats) != 1 || cats[0].Name != "irodori" || !cats[0].Clone {
		t.Fatalf("unexpected ReadSpeechCpp: %+v err=%v", cats, err)
	}
}
