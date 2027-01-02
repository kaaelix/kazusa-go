package httpapi

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

var (
	voicePreSynthMu     sync.Mutex
	voicePreSynthQ      chan voiceSpeakInput
	voicePreSynthServer *Server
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
	// Match `makeVoice` in `voices/register.ts:908-916`: hold model and check `voice_caption` (`describe`) capability.
	s.speechLoadMu.Lock()
	_, held, rerr := voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
	if rerr != nil {
		s.speechLoadMu.Unlock()
		return rerr
	}
	if modelName != "" && (held == nil || held.Name != modelName) {
		if lerr := voices.LoadSpeechCppModel(ctx, vBase, modelName, vKey, nil); lerr != nil {
			s.speechLoadMu.Unlock()
			return lerr
		}
		s.speechGivenMu.Lock()
		s.speechGiven = make(map[string]string)
		s.speechGivenMu.Unlock()
		_, held, rerr = voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
		if rerr != nil {
			s.speechLoadMu.Unlock()
			return rerr
		}
	}
	s.speechLoadMu.Unlock()
	if held != nil {
		hasCaption := false
		for _, opt := range held.Options {
			if opt == "voice_caption" {
				hasCaption = true
				break
			}
		}
		if !hasCaption {
			return fmt.Errorf("active voice model does not support generating a voice from a description")
		}
		if held.ID != "" {
			modelName = held.ID
		}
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
				cloneCapable := s.isCloneCapableVoiceModel(ctx, prov, model)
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
	// Match voices/register.ts:754-757: portrait's mood, never its filename (`swimsuit-shy` -> `shy`).
	if face := strings.TrimSpace(in.Face); face != "" && charWS != "" {
		if p, ok := scene.ReadPortraits(charWS).Portraits[face]; ok && p.Mood != "" {
			mood = p.Mood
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

	// Detach synthesis context from first caller so a disconnecting caller never breaks concurrent waiters (`voices/register.ts:727,789-790`).
	jobCtx, jobCancel := context.WithTimeout(context.Background(), 90*time.Second)
	go func() {
		defer jobCancel()
		a, c, e := s.synthesizeCharacterVoiceUncached(jobCtx, in, prov, model, voiceID, voiceSource, style, charWS, text, cue, mood, targetLang, directions, sel.Voice, ck, cc)
		call.audio, call.ct, call.err = a, c, e
		close(call.done)
		s.voiceFlightMu.Lock()
		if s.voiceFlight[ck] == call {
			delete(s.voiceFlight, ck)
		}
		s.voiceFlightMu.Unlock()
	}()
	select {
	case <-call.done:
		return call.audio, call.ct, true, call.err
	case <-ctx.Done():
		return nil, "", true, ctx.Err()
	}
}

func (s *Server) synthesizeCharacterVoiceUncached(ctx context.Context, in voiceSpeakInput, prov, model, voiceID, voiceSource, style, charWS, text, cue, mood, targetLang, directions, selVoice, ck string, cc *voices.ClipCache) (audio []byte, ct string, err error) {
	stLoader := s.skillTextLoader(strings.TrimSpace(in.ID))
	vs := s.readVoiceSettingsMap()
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
				tctx, tcancel := context.WithTimeout(ctx, 60*time.Second)
				reworked, terr := s.llm.ChatCompletion(tctx, bURL, key, mdl, []providers.ChatMessage{
					{Role: "system", Content: sysPrompt},
					{Role: "user", Content: userLine},
				}, 4000)
				tcancel()
				if terr == nil && strings.TrimSpace(reworked) != "" {
					spokenText = strings.TrimSpace(reworked)
					reworkedOK = true
				} else if terr != nil && targetLang != "" {
					return nil, "", terr
				}
			}
		}
	}
	// Match voices/register.ts:811-824: fail whenever translation was requested and did not succeed.
	if targetLang != "" && !reworkedOK {
		return nil, "", fmt.Errorf("The translation model said nothing.")
	}
	if (!reworkedOK || directions == "") && cue != "" {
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
	isSpeechCpp := prov == "speechcpp" || prov == "speech-cpp"
	holdSpeechCpp := func(forceReload bool) (*voices.HeldModel, error) {
		s.speechLoadMu.Lock()
		defer s.speechLoadMu.Unlock()
		_, held, rerr := voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
		if rerr != nil {
			return nil, rerr
		}
		if model != "" && (forceReload || held == nil || held.Name != model) && vBase != "" {
			if lerr := voices.LoadSpeechCppModel(ctx, vBase, model, vKey, nil); lerr != nil {
				return nil, lerr
			}
			// Clear cached uploaded voices only after reload completes so in-flight old-model calls cannot poison it.
			s.speechGivenMu.Lock()
			s.speechGiven = make(map[string]string)
			s.speechGivenMu.Unlock()
			_, held, rerr = voices.ReadSpeechCpp(ctx, vBase, vKey, nil)
			if rerr != nil {
				return nil, rerr
			}
		}
		return held, nil
	}
	applySpeechCpp := func(held *voices.HeldModel) {
		if held == nil {
			return
		}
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
	if isSpeechCpp {
		speakReq.ResponseFormat = "wav"
		if vBase != "" {
			held, herr := holdSpeechCpp(false)
			if herr != nil {
				return nil, "", herr
			}
			applySpeechCpp(held)
			if len(recWav) > 0 {
				sid, gerr := s.ensureSpeechCppVoice(ctx, vBase, vKey, voiceID, recWav, false)
				if gerr != nil {
					return nil, "", gerr
				}
				if sid != "" {
					speakReq.VoiceID = sid
				}
			}
		}
	} else if len(recWav) > 0 {
		speakReq.Recording = recWav
		speakReq.VoiceID = ""
	}
	audio, ct, err = s.tts.Speak(ctx, speakReq)
	if err != nil && isSpeechCpp && vBase != "" {
		if held, herr := holdSpeechCpp(true); herr == nil {
			applySpeechCpp(held)
		}
		if len(recWav) > 0 {
			if sid, gerr := s.ensureSpeechCppVoice(ctx, vBase, vKey, voiceID, recWav, true); gerr == nil && sid != "" {
				speakReq.VoiceID = sid
			}
		}
		audio, ct, err = s.tts.Speak(ctx, speakReq)
	}
	if err != nil {
		return nil, "", err
	}
	// Match voices/register.ts:847: only persist to cache if requested translation/acting succeeded.
	if (directions == "" && targetLang == "") || reworkedOK {
		cc.Put(ck, ct, audio)
	}
	return audio, ct, nil
}

// ensureSpeechCppVoice mirrors `giveRecording` + `given` set in kazusa-ref `voices/register.ts:700-725`.
func (s *Server) ensureSpeechCppVoice(ctx context.Context, addr, apiKey, voiceName string, wav []byte, force bool) (string, error) {
	base := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(addr), "/"), "/v1")
	key := base + "\x00" + voiceName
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

// isCloneCapableVoiceModel checks per-model clone capability (`model.option.clone` in `voices/register.ts`).
func (s *Server) isCloneCapableVoiceModel(ctx context.Context, prov, model string) bool {
	switch prov {
	case "speechcpp", "speech-cpp":
		if vBase, vKey := s.voiceProviderConfig("speechcpp"); vBase != "" {
			if cats, held, err := voices.ReadSpeechCpp(ctx, vBase, vKey, nil); err == nil {
				if held != nil && (model == "" || held.Name == model || held.ID == model) {
					return held.Clone
				}
				for _, cm := range cats {
					if cm.Name == model {
						return cm.Clone
					}
				}
			}
		}
		return false
	case "fish-audio":
		return true
	case "openrp":
		if models, err := voices.FetchOpenRPSpeechModels(ctx, nil); err == nil {
			for _, m := range models {
				if m.ID == model {
					return m.Clone
				}
			}
		}
		return false
	default:
		return false
	}
}

// synthesizeCharacterVoiceAsync queues pre-synthesis in FIFO order on a single worker
// matching `queue = queue.then(...)` in kazusa-ref `voices/register.ts:253-277`.
func (s *Server) synthesizeCharacterVoiceAsync(in voiceSpeakInput) {
	voicePreSynthMu.Lock()
	if voicePreSynthQ == nil || voicePreSynthServer != s {
		ch := make(chan voiceSpeakInput, 64)
		voicePreSynthQ = ch
		voicePreSynthServer = s
		go func(srv *Server, q <-chan voiceSpeakInput) {
			for item := range q {
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				if _, _, _, err := srv.synthesizeCharacterVoice(ctx, item); err != nil {
					fmt.Fprintf(os.Stderr, "[voice] pre-synth failed for %s: %v\n", item.ID, err)
				}
				cancel()
			}
		}(s, ch)
	}
	q := voicePreSynthQ
	voicePreSynthMu.Unlock()
	select {
	case q <- in:
	default:
		fmt.Fprintf(os.Stderr, "[voice] pre-synth queue full; skipping clip for %s\n", in.ID)
	}
}
