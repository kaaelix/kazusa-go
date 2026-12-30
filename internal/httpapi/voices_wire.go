package httpapi

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

type voiceFlightCall struct {
	done  chan struct{}
	audio []byte
	ct    string
	err   error
}

type voiceSpeakInput struct {
	ID       string
	Provider string
	VoiceID  string
	Text     string
	Face     string
	Mood     string
	Message  bool
}

func (s *Server) readVoiceSettingsMap() map[string]any {
	var vs map[string]any
	if s.store != nil {
		_ = s.store.GetWorldJSON("voice_settings", &vs)
	}
	if vs == nil {
		vs = map[string]any{}
	}
	when, _ := vs["when"].(string)
	if when == "" {
		when = "players"
	}
	out := map[string]any{"when": when}
	if l, ok := vs["language"].(string); ok && l != "" {
		out["language"] = l
	}
	if tm, ok := vs["translationModel"].(string); ok && tm != "" {
		out["translationModel"] = tm
	}
	return out
}

// describeCharacterVoice mirrors `makeVoice` in kazusa-ref `voices/register.ts:902-923`:
// synthesizes a reference WAV via speech.cpp (`voice_caption` + random seed); returns an error
// on failure instead of silently overwriting `style`.
func (s *Server) describeCharacterVoice(ctx context.Context, ws, description, sample string) error {
	desc := strings.TrimSpace(description)
	if desc == "" {
		return fmt.Errorf("description is required")
	}
	if s.tts == nil {
		return fmt.Errorf("voice client not configured")
	}
	sel := s.readModelSelection()
	prov, modelName, _ := strings.Cut(sel.Voice, "/")
	if prov != "speechcpp" && prov != "speech-cpp" {
		return fmt.Errorf("active voice model does not support generating a voice from a description")
	}
	vBase, vKey := s.voiceProviderConfig("speechcpp")
	if vBase == "" {
		return fmt.Errorf("speech.cpp address not configured")
	}
	smp := strings.TrimSpace(sample)
	if smp == "" {
		smp = "Hello there, it is good to see you again."
	}
	var seedBuf [4]byte
	_, _ = rand.Read(seedBuf[:])
	seed := int(seedBuf[0])<<24 | int(seedBuf[1])<<16 | int(seedBuf[2])<<8 | int(seedBuf[3])
	if seed < 0 {
		seed = -seed
	}
	wav, ct, err := s.tts.Speak(ctx, voices.SpeakRequest{
		Provider:       "speechcpp",
		Model:          modelName,
		VoiceID:        "none",
		Text:           smp,
		ResponseFormat: "wav",
		ExtraBody:      map[string]any{"voice_caption": desc, "seed": seed},
		BaseURL:        vBase,
		APIKey:         vKey,
	})
	if err != nil {
		return err
	}
	if !strings.Contains(ct, "wav") && !voices.IsWave(wav) {
		return fmt.Errorf("voice model did not return a WAV recording")
	}
	return voices.SaveRecording(ws, wav, voices.RecordingMeta{
		Source:      "description",
		Description: desc,
	})
}

// synthesizeCharacterVoice is the single source of truth for TTS synthesis shared by
// `POST /kazusa/voice/speak`, `[voice]` message pre-synthesis, and `followLines` (`when == "always"`).
// Mirrors kazusa-ref `voices/register.ts:739-858` (portrait mood, acting/translation, speech.cpp upload+retry,
// hosted cloning `input_references`, in-flight deduplication, and ClipCache).
func (s *Server) synthesizeCharacterVoice(ctx context.Context, in voiceSpeakInput) (audio []byte, ct string, found bool, err error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return nil, "", false, nil
	}
	prov := strings.TrimSpace(in.Provider)
	model := ""
	sel := s.readModelSelection()
	if prov == "" && sel.Voice != "" && sel.Voice != "off" {
		if p, m, ok := strings.Cut(sel.Voice, "/"); ok {
			prov, model = p, m
		}
	}
	if prov == "" {
		return nil, "", false, nil
	}
	voiceID := strings.TrimSpace(in.VoiceID)
	voiceSource := "preset"
	style := ""
	charWS := ""
	if cid := strings.TrimSpace(in.ID); cid != "" {
		if ws := s.safeWorkspaceDir(cid); ws != "" {
			charWS = ws
			vf, ver := voices.ReadVoiceProfile(ws)
			style = vf.Style
			if voiceID == "" {
				kept := prov
				if prov == "openrp" {
					if maker, _, ok := strings.Cut(model, "/"); ok && maker != "" {
						kept = "openrp/" + maker
					}
				}
				cloneCapable := prov == "speechcpp" || prov == "speech-cpp" || prov == "openrp" || prov == "fish-audio"
				if v, ok := voices.VoiceFor(vf, ver, kept, cloneCapable, cid); ok {
					voiceID = v.ID
					voiceSource = v.Source
				}
			}
		}
	}
	if voiceID == "" {
		return nil, "", false, nil
	}

	mood := strings.TrimSpace(in.Mood)
	if face := strings.TrimSpace(in.Face); face != "" && charWS != "" {
		if p, ok := scene.ReadPortraits(charWS).Portraits[face]; ok && p.Mood != "" {
			mood = p.Mood
		} else if mood == "" {
			mood = face
		}
	}
	cue := voices.SpeakingCue(style, voiceSource, mood, strings.Contains(strings.ToLower(sel.Voice), "gemini"))
	vs := s.readVoiceSettingsMap()
	targetLang, _ := vs["language"].(string)
	targetLang = strings.TrimSpace(targetLang)
	stLoader := s.skillTextLoader(strings.TrimSpace(in.ID))
	directions := ""
	if in.Message {
		directions = voices.ActingDirections(func(ref string) (string, bool) {
			txt, ok, _ := stLoader.Maybe(ref, nil)
			return txt, ok
		}, sel.Voice)
	}

	cacheInput := text + "\x00" + cue + "\x00" + targetLang
	if directions != "" {
		cacheInput += "\x00acted"
	}
	ck := voices.ClipKey(prov, model, voiceID, cacheInput)
	cc := s.sharedClipCache()
	if data, ctype, ok := cc.Get(ck); ok {
		return data, ctype, true, nil
	}
	if s.tts == nil {
		return nil, "", true, fmt.Errorf("voice client not configured")
	}

	// Singleflight deduplication matching `speaking` map in kazusa-ref `voices/register.ts:727,789-790`.
	s.voiceFlightMu.Lock()
	if s.voiceFlight == nil {
		s.voiceFlight = make(map[string]*voiceFlightCall)
	}
	if inflight, ok := s.voiceFlight[ck]; ok {
		s.voiceFlightMu.Unlock()
		select {
		case <-inflight.done:
			return inflight.audio, inflight.ct, true, inflight.err
		case <-ctx.Done():
			return nil, "", true, ctx.Err()
		}
	}
	call := &voiceFlightCall{done: make(chan struct{})}
	s.voiceFlight[ck] = call
	s.voiceFlightMu.Unlock()

	defer func() {
		call.audio = audio
		call.ct = ct
		call.err = err
		close(call.done)
		s.voiceFlightMu.Lock()
		if s.voiceFlight[ck] == call {
			delete(s.voiceFlight, ck)
		}
		s.voiceFlightMu.Unlock()
	}()

	spokenText := text
	reworkedOK := false
	if (directions != "" || targetLang != "") && s.llm != nil {
		trRef, _ := vs["translationModel"].(string)
		trProv, trModel := "", ""
		if p, m, ok := strings.Cut(strings.TrimSpace(trRef), "/"); ok {
			trProv, trModel = p, m
		}
		bURL, key, mdl := s.loadLLMConfig(trProv)
		if trModel != "" {
			mdl = trModel
		}
		if bURL != "" && mdl != "" {
			var sysPrompt string
			userLine := spokenText
			langName := voices.LanguageDisplayName(targetLang)
			if directions != "" {
				var parts []string
				if p, ok, _ := stLoader.Maybe("voice-acting#prompt", nil); ok && p != "" {
					parts = append(parts, p)
				}
				if langName != "" {
					if p, ok, _ := stLoader.Maybe("voice-acting#into", map[string]any{"name": langName}); ok && p != "" {
						parts = append(parts, p)
					}
				} else if p, ok, _ := stLoader.Maybe("voice-acting#as-written", nil); ok && p != "" {
					parts = append(parts, p)
				}
				if voiceSource == "preset" && style != "" {
					if p, ok, _ := stLoader.Maybe("voice-acting#always", map[string]any{"style": style}); ok && p != "" {
						parts = append(parts, p)
					}
				}
				if p, ok, _ := stLoader.Maybe("voice-acting#directing", nil); ok && p != "" {
					parts = append(parts, p)
				}
				parts = append(parts, directions)
				if p, ok, _ := stLoader.Maybe("voice-acting#answer", nil); ok && p != "" {
					parts = append(parts, p)
				}
				sysPrompt = strings.Join(parts, "\n\n")
				if msgCue := voices.SpeakingCue("", voiceSource, mood, false); msgCue != "" {
					userLine = msgCue + " " + spokenText
				}
			} else {
				sysPrompt = fmt.Sprintf("Translate the following spoken dialogue naturally into %s. Return ONLY the translated dialogue line with no notes, quotes, or explanations.", langName)
				if skillPrompt, ok, _ := stLoader.Maybe("voice-translation#prompt", map[string]any{"language": langName}); ok && strings.TrimSpace(skillPrompt) != "" {
					sysPrompt = skillPrompt
				}
			}
			if sysPrompt != "" {
				tctx, tcancel := context.WithTimeout(ctx, 30*time.Second)
				reworked, terr := s.llm.ChatCompletion(tctx, bURL, key, mdl, []providers.ChatMessage{
					{Role: "system", Content: sysPrompt},
					{Role: "user", Content: userLine},
				}, 512)
				tcancel()
				if terr == nil && strings.TrimSpace(reworked) != "" {
					spokenText = strings.TrimSpace(reworked)
					reworkedOK = true
				}
			}
		}
	}
	// Match voices/register.ts:820-824: if voice message translation failed when a target language is set, surface error;
	// if acting failed without targetLang, still prepend `[cue]`.
	if in.Message && targetLang != "" && !reworkedOK && s.llm != nil {
		return nil, "", true, fmt.Errorf("The translation model said nothing.")
	}
	if (!reworkedOK || directions == "") && cue != "" && (prov == "elevenlabs" || prov == "speechcpp" || prov == "speech-cpp" || prov == "openrp" || prov == "google" || prov == "gemini") {
		spokenText = cue + " " + spokenText
	}

	vBase, vKey := s.voiceProviderConfig(prov)
	speakReq := voices.SpeakRequest{
		Provider: prov,
		Model:    model,
		VoiceID:  voiceID,
		Text:     spokenText,
		BaseURL:  vBase,
		APIKey:   vKey,
	}
	var recWav []byte
	if voiceSource != "preset" && charWS != "" {
		if wav, _, _, _, hasRec := voices.ReadRecordingInfo(charWS); hasRec {
			recWav = wav
		}
	}
	if prov == "speechcpp" || prov == "speech-cpp" {
		speakReq.ResponseFormat = "wav"
		_, held, _ := voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
		// Match `hold(model)` in `voices/register.ts:593-618`: load selected speech.cpp model if not currently held.
		if model != "" && (held == nil || held.Name != model) && vBase != "" {
			if lerr := voices.LoadSpeechCppModel(ctx, vBase, model, vKey, nil); lerr == nil {
				_, held, _ = voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
			}
		}
		if held != nil {
			if held.ID != "" {
				speakReq.Model = held.ID
			}
			asked := map[string]any{"seed": 1}
			effectiveLang := targetLang
			if effectiveLang == "" && len(held.Languages) == 1 {
				effectiveLang = held.Languages[0]
			}
			if effectiveLang != "" {
				for _, l := range held.Languages {
					if l == effectiveLang {
						asked["language"] = effectiveLang
						break
					}
				}
			}
			speakReq.ExtraBody = voices.TakenOptions(*held, asked)
		}
		if len(recWav) > 0 && vBase != "" {
			if sid, gerr := s.ensureSpeechCppVoice(ctx, vBase, vKey, voiceID, recWav, false); gerr == nil && sid != "" {
				speakReq.VoiceID = sid
			}
		}
	} else if len(recWav) > 0 {
		speakReq.Recording = recWav
		speakReq.VoiceID = ""
	}
	audio, ct, err = s.tts.Speak(ctx, speakReq)
	if err != nil && (prov == "speechcpp" || prov == "speech-cpp") && len(recWav) > 0 && vBase != "" {
		if sid, gerr := s.ensureSpeechCppVoice(ctx, vBase, vKey, voiceID, recWav, true); gerr == nil && sid != "" {
			speakReq.VoiceID = sid
		}
		audio, ct, err = s.tts.Speak(ctx, speakReq)
	}
	if err != nil {
		return nil, "", true, err
	}
	// Match voices/register.ts:847: only persist to cache if requested translation/acting succeeded.
	if (directions == "" && targetLang == "") || reworkedOK {
		cc.Put(ck, ct, audio)
	}
	return audio, ct, true, nil
}

// ensureSpeechCppVoice mirrors `giveRecording` + `given` set in kazusa-ref `voices/register.ts:700-725`:
// uploads `reference.wav` once per server+voiceName and caches the server's returned `voice_id`
// (or `voiceName` on stock speech.cpp) so every subsequent line reuses the exact cloned voice ID.
func (s *Server) ensureSpeechCppVoice(ctx context.Context, addr, apiKey, voiceName string, wav []byte, force bool) (string, error) {
	key := strings.TrimRight(strings.TrimSpace(addr), "/") + "\x00" + voiceName
	if !force {
		s.speechGivenMu.Lock()
		if sid, ok := s.speechGiven[key]; ok && sid != "" {
			s.speechGivenMu.Unlock()
			return sid, nil
		}
		s.speechGivenMu.Unlock()
	}
	sid, err := voices.AddSpeechCppVoice(ctx, addr, voiceName, wav, apiKey, nil)
	if err != nil {
		return "", err
	}
	s.speechGivenMu.Lock()
	if s.speechGiven == nil {
		s.speechGiven = make(map[string]string)
	}
	s.speechGiven[key] = sid
	s.speechGivenMu.Unlock()
	return sid, nil
}

// synthesizeCharacterVoiceAsync pre-synthesizes a clip in the background through the exact same
// pipeline and ClipCache key as `POST /kazusa/voice/speak`.
func (s *Server) synthesizeCharacterVoiceAsync(in voiceSpeakInput) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		_, _, _, _ = s.synthesizeCharacterVoice(ctx, in)
	}()
}
