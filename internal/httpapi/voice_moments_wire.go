package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

const voiceLatelyMS = 30 * 60_000

func (s *Server) ensureVoiceMoments() *voices.MomentTracker {
	s.voiceMomentsMu.Lock()
	defer s.voiceMomentsMu.Unlock()
	if s.voiceMoments == nil {
		s.voiceMoments = voices.NewMomentTracker()
	}
	return s.voiceMoments
}

// isCharacterVoiced mirrors `voices.voiced(agentId)` in kazusa-ref `voices/register.ts:1279-1288`.
func (s *Server) isCharacterVoiced(agentID string) bool {
	if s.store == nil || agentID == "" {
		return false
	}
	sel := s.readModelSelection()
	if sel.Voice == "" || sel.Voice == "off" {
		return false
	}
	prov, modelName, ok := strings.Cut(sel.Voice, "/")
	if !ok || prov == "" {
		return false
	}
	kept := prov
	if prov == voices.OpenRPID {
		if maker, _, mok := strings.Cut(modelName, "/"); mok && maker != "" {
			kept = "openrp/" + maker
		}
	}
	cloneCapable := prov == "speechcpp" || prov == "speech-cpp" || prov == "openrp" || prov == "fish-audio"
	var vs map[string]any
	if s.store.GetWorldJSON("voice_settings", &vs) {
		if m, ok := vs["messages"].(bool); ok && !m {
			return false
		}
		if allow, ok := vs["messages"].([]any); ok && len(allow) > 0 {
			found := false
			for _, x := range allow {
				if sx, ok := x.(string); ok && sx == agentID {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	ws := s.safeWorkspaceDir(agentID)
	if ws == "" {
		return false
	}
	vf, ver := voices.ReadVoiceProfile(ws)
	vp, ok := voices.VoiceFor(vf, ver, kept, cloneCapable, agentID)
	return ok && vp.ID != ""
}

// loadVoiceJudgmentRubric mirrors `rubricOf` in kazusa-ref `voices/moment.ts:138-152`:
// searches agent -> world -> engine skills for `voice-judgment/SKILL.md` so edits take hold without restart.
func (s *Server) loadVoiceJudgmentRubric(agentID string) (*voices.VoiceJudgmentRubric, error) {
	st := s.skillTextLoader(agentID)
	if st.CandidateRoots != nil {
		for _, root := range st.CandidateRoots() {
			p := filepath.Join(root, "voice-judgment", "SKILL.md")
			raw, err := os.ReadFile(p)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, err
			}
			return voices.ParseVoiceJudgmentRubric(string(raw))
		}
	}
	return nil, fmt.Errorf("no voice-judgment skill found")
}

// buildPersonBrief mirrors `brief` in kazusa-ref `memory/register.ts:938-944`.
func (s *Server) buildPersonBrief(id string, page *markdown.Page, about bool) map[string]any {
	name := s.actorName(id)
	if page != nil && strings.TrimSpace(page.Name) != "" {
		name = strings.TrimSpace(page.Name)
	}
	out := map[string]any{"name": name}
	if page == nil {
		return out
	}
	if sum := strings.TrimSpace(page.Summary); sum != "" {
		out["summary"] = sum
	}
	if rel := strings.TrimSpace(page.Frontmatter.Relation); rel != "" {
		out["relation"] = rel
	}
	if len(page.Frontmatter.In) > 0 {
		groups := make([]string, 0, len(page.Frontmatter.In))
		for _, g := range page.Frontmatter.In {
			if ref := strings.TrimSpace(g.Ref); ref != "" {
				groups = append(groups, ref)
			}
		}
		if len(groups) > 0 {
			out["groups"] = groups
		}
	}
	if about {
		if lead := strings.TrimSpace(page.Lead); lead != "" {
			if rs := []rune(lead); len(rs) > 500 {
				lead = string(rs[:500])
			}
			out["about"] = lead
		}
	}
	return out
}

// buildAcquaintance mirrors `memory.acquaintance(agentId, otherId)` in kazusa-ref `memory/register.ts:937-955`.
func (s *Server) buildAcquaintance(wm *memory.WorldModel, personal map[string]markdown.Page, agentID, otherID string) (you, them, yours map[string]any, hasYours bool) {
	var youPg, themPg, yoursPg *markdown.Page
	if wm != nil {
		if p, ok := wm.Pages[agentID]; ok {
			cp := p
			youPg = &cp
		}
		if p, ok := wm.Pages[otherID]; ok {
			cp := p
			themPg = &cp
		}
	}
	if personal != nil {
		if p, ok := personal[otherID]; ok {
			cp := p
			yoursPg = &cp
			hasYours = true
		}
	}
	familiar := hasYours
	if wm != nil {
		d := wm.Depth(agentID, otherID, hasYours).Depth
		familiar = d == memory.DepthFamiliar || d == memory.DepthIntimate
	}
	you = s.buildPersonBrief(agentID, youPg, true)
	them = s.buildPersonBrief(otherID, themPg, familiar)
	if hasYours {
		yours = s.buildPersonBrief(otherID, yoursPg, true)
	}
	return you, them, yours, hasYours
}

// prepareVoiceMoment mirrors `createVoiceMoments().prepare()` in kazusa-ref `voices/moment.ts:333-497`.
func (s *Server) prepareVoiceMoment(ctx context.Context, agentID, cid, message string, simMS int64, sessionKeys, exceptKeys []string) {
	mt := s.ensureVoiceMoments()
	turnGen := mt.BeginTurn(agentID)
	started := time.Now()
	if !s.isCharacterVoiced(agentID) {
		return
	}
	route, _, useDec, isJev := s.resolveDecisionRoute()
	if (!useDec && !isJev) || route.URL == "" || route.Model == "" {
		return
	}
	model := route.Model
	if !decisionCB.Allow(time.Now()) {
		return
	}
	// Sleeping characters don't send voice notes until awake.
	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(agentID, "task", &curTask) && curTask.ID != ""
	if hasTask && curTask.Type == taskman.CatSleeping && curTask.EndAtMS > simMS {
		return
	}
	var locRec location.LocationRecord
	hasLoc := s.store != nil && s.store.GetAgentJSON(agentID, "location", &locRec)
	var moving bool
	var tripFrom int64
	wayTitle := "not going anywhere"
	placeTitle := "unknown"
	fm := s.ensureFullMap()
	if hasLoc {
		pos := location.PositionAt(locRec, simMS)
		if pos.Kind == "traveling" && pos.Trip != nil {
			moving = true
			tripFrom = pos.Trip.DepartAt
			if tripFrom <= 0 && hasTask && curTask.StartedAtMS > 0 {
				tripFrom = curTask.StartedAtMS
			}
			destName := pos.Trip.To
			if fm != nil {
				if p, ok := fm.Places[pos.Trip.To]; ok && p.Name != "" {
					destName = p.Name
				}
			}
			wayTitle = "On the way to " + destName
		} else if pos.PlaceID != "" {
			placeTitle = pos.PlaceID
			if fm != nil {
				if p, ok := fm.Places[pos.PlaceID]; ok && p.Name != "" {
					placeTitle = p.Name
				}
			}
		}
	}
	const dayMS = 24 * 3_600_000
	sinceSent := simMS - dayMS
	if moving && tripFrom > 0 && tripFrom < sinceSent {
		sinceSent = tripFrom
	}
	// Gather full prior voice message timestamps & recent DM counterparties directly from MessageStore (`voices/moment.ts:352-356`).
	var sentTimes []int64
	var textedDMs []string
	seenTexted := make(map[string]bool)
	if s.msgSvc != nil {
		sentTimes = s.msgSvc.VoicedAt(agentID, sinceSent)
		for _, sk := range s.msgSvc.TextedWith(agentID, simMS-dayMS) {
			if _, after, ok := strings.Cut(sk, ":chat:direct:"); ok && after != "" && !strings.HasPrefix(after, "user:") && !strings.HasPrefix(after, "guest:") && !seenTexted[after] {
				seenTexted[after] = true
				textedDMs = append(textedDMs, after)
			}
		}
	}
	spaced := voices.Spacing(simMS, sentTimes, moving, tripFrom)
	if spaced <= 0 {
		return
	}
	// Exclude characters co-located here (you speak to them aloud instead of sending a voice note).
	here := make(map[string]bool)
	withYou := []string{}
	if hasLoc && !moving && locRec.PlaceID != "" && s.store != nil {
		if chars, err := s.store.ListCharacters(); err == nil {
			for _, c := range chars {
				if c.ID == agentID || (s.stage != nil && !s.stage.IsOnstage(c.ID)) {
					continue
				}
				var oRec location.LocationRecord
				otherPlace := c.Location
				if s.store.GetAgentJSON(c.ID, "location", &oRec) && (oRec.PlaceID != "" || oRec.Trip != nil) {
					pos := location.PositionAt(oRec, simMS)
					if pos.Kind != "at" {
						continue
					}
					otherPlace = pos.PlaceID
				}
				if otherPlace == locRec.PlaceID {
					here[c.ID] = true
					withYou = append(withYou, s.actorName(c.ID))
				}
			}
		}
	}
	type candidate struct {
		id         string
		sessionKey string
		key        string
		name       string
	}
	candKeys := []string{"a", "b", "c"}
	var cands []candidate
	addedCand := make(map[string]bool)
	addCand := func(otherID string) {
		if len(cands) >= len(candKeys) || otherID == "" || otherID == agentID || here[otherID] || addedCand[otherID] {
			return
		}
		if strings.HasPrefix(otherID, "user:") || strings.HasPrefix(otherID, "guest:") {
			return
		}
		addedCand[otherID] = true
		cands = append(cands, candidate{
			id:         otherID,
			sessionKey: fmt.Sprintf("agent:%s:chat:direct:%s", agentID, otherID),
			key:        candKeys[len(cands)],
			name:       s.actorName(otherID),
		})
	}
	// Match `voices/moment.ts:362-375`: reversed delivery.sessionKeys matching `:chat:direct:<id>`, then textedDMs.
	if len(sessionKeys) > 0 {
		for i := len(sessionKeys) - 1; i >= 0; i-- {
			if _, after, ok := strings.Cut(sessionKeys[i], ":chat:direct:"); ok && after != "" {
				addCand(after)
			}
		}
	} else if strings.HasPrefix(cid, "direct:") && s.msgSvc != nil && s.msgSvc.HasChat(cid) {
		for _, m := range s.msgSvc.MembersOf(cid) {
			addCand(m)
		}
	}
	for _, otherID := range textedDMs {
		addCand(otherID)
	}
	if len(cands) == 0 {
		return
	}

	// Load rubric strictly from `voice-judgment/SKILL.md` (`voices/moment.ts:134-153,376-379`).
	rubric, rerr := s.loadVoiceJudgmentRubric(agentID)
	if rerr != nil || rubric == nil {
		return
	}
	candKeyList := make([]string, len(cands))
	for i, c := range cands {
		candKeyList[i] = c.key
	}
	weights := rubric.Weights
	rubricVer := rubric.Version
	questions, qerr := rubric.BuildQuestions(candKeyList)
	if qerr != nil {
		return
	}
	if weights.Limit > spaced {
		return
	}

	// Build full `moment.ts:411-443` state: acquaintance (`you`, `them`, `whatTheyAreToYou`),
	// `chatWithThem` (last 6 lines), `notedDuringIt` (last 3 task notes), `saidAroundYouLately` (last 8 in-person lines).
	var wm *memory.WorldModel
	var personal map[string]markdown.Page
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		wm = mi.World()
		personal = mi.Personal(agentID)
	}
	var youBrief map[string]any
	peopleState := make(map[string]any, len(cands))
	for i, c := range cands {
		you, them, yours, hasYours := s.buildAcquaintance(wm, personal, agentID, c.id)
		if i == 0 {
			youBrief = you
		}
		if hasYours {
			them["whatTheyAreToYou"] = yours
		} else {
			them["whatTheyAreToYou"] = "You have written nothing about them."
		}
		chatLines := []string{}
		if s.msgSvc != nil {
			lines := s.msgSvc.RecentLines(agentID, []string{c.sessionKey}, simMS, exceptKeys, messaging.TailShape{
				ClosedChunks: 1,
				Minutes:      24 * 60,
				MaxTokens:    16_000,
			})
			if len(lines) > 6 {
				lines = lines[len(lines)-6:]
			}
			for _, ln := range lines {
				chatLines = append(chatLines, ln.SenderName+": "+ln.Text)
			}
		}
		them["chatWithThem"] = chatLines
		peopleState[c.key] = them
	}
	if youBrief == nil {
		youBrief = s.buildPersonBrief(agentID, nil, true)
	}

	notedDuringIt := []string{}
	if hasTask && s.store != nil {
		notes := taskman.NotesOf(s.store, agentID, curTask.ID)
		if len(notes) > 3 {
			notes = notes[len(notes)-3:]
		}
		for _, n := range notes {
			if txt := strings.TrimSpace(n.Text); txt != "" {
				notedDuringIt = append(notedDuringIt, txt)
			}
		}
	}

	saidAroundYouLately := []string{}
	if s.msgSvc != nil {
		sinceAloud := simMS - voiceLatelyMS
		if inPersonChats := s.msgSvc.TalkedInPerson(agentID, sinceAloud); len(inPersonChats) > 0 {
			lines := s.msgSvc.RecentLines(agentID, inPersonChats, simMS, nil, messaging.TailShape{
				ClosedChunks: 0,
				Minutes:      voiceLatelyMS / 60_000,
				MaxTokens:    1_000_000,
			})
			var recentAloud []messaging.ChatLine
			for _, ln := range lines {
				if ln.Timestamp >= sinceAloud {
					recentAloud = append(recentAloud, ln)
				}
			}
			if len(recentAloud) > 8 {
				recentAloud = recentAloud[len(recentAloud)-8:]
			}
			for _, ln := range recentAloud {
				saidAroundYouLately = append(saidAroundYouLately, ln.SenderName+": "+ln.Text)
			}
		}
	}

	actState := any("nothing in particular")
	if hasTask {
		actState = map[string]any{"type": string(curTask.Type), "description": curTask.Description}
	}
	clipped := message
	if rs := []rune(clipped); len(rs) > 1500 {
		clipped = string(rs[:1500]) + " [...]"
	}
	stateObj := map[string]any{
		"you":                 youBrief,
		"currentActivity":     actState,
		"notedDuringIt":       notedDuringIt,
		"onTheWay":            wayTitle,
		"place":               placeTitle,
		"withYou":             withYou,
		"saidAroundYouLately": saidAroundYouLately,
		"justArrived":         clipped,
		"people":              peopleState,
	}
	stateBytes, _ := json.Marshal(stateObj)
	jctx, cancel := context.WithTimeout(ctx, time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	ans, usage, handled, err := s.callDecisionQuestionsOptional(jctx, agentID, string(stateBytes), questions)
	if !handled || ctx.Err() != nil {
		return
	}
	s.recordDecisionUsage(agentID, s.decisionProviderName(), model, usage, err != nil)
	peopleIDs := make([]string, len(cands))
	for i, c := range cands {
		peopleIDs[i] = c.id
	}
	recordFailure := func(note string) {
		if s.decDB != nil {
			_ = s.decDB.RecordVoice(agentID, perception.VoiceMomentRecord{
				SimTime:       simMS,
				WallTime:      time.Now().UnixMilli(),
				People:        peopleIDs,
				Moving:        moving,
				Spacing:       spaced,
				Passed:        []string{},
				RubricVersion: rubricVer,
				MS:            time.Since(started).Milliseconds(),
				Note:          note,
			})
		}
	}
	if err != nil {
		recordFailure(err.Error())
		return
	}
	news := jevAnswerChoice(ans, "news")
	typing := jevAnswerChoice(ans, "typing")
	around := jevAnswerChoice(ans, "around")
	if !voices.ValidMomentLevel("news", news) || !voices.ValidMomentLevel("typing", typing) || !voices.ValidMomentLevel("around", around) {
		recordFailure("unusable voice judgment answer")
		return
	}
	passedIDs := []string{}
	var passedLabels []string
	var passedSKs []string
	scores := make([]float64, len(cands))
	answersLog := make([]voices.MomentAnswers, len(cands))
	for i, c := range cands {
		them := jevAnswerChoice(ans, "them_"+c.key)
		if !voices.ValidMomentLevel("them", them) {
			recordFailure("unusable them answer for " + c.id)
			return
		}
		a := voices.MomentAnswers{Them: them, News: news, Typing: typing, Around: around}
		answersLog[i] = a
		sc := voices.Score(weights, a, moving, spaced, 1.0)
		scores[i] = sc
		if sc >= weights.Limit {
			passedIDs = append(passedIDs, c.id)
			label := "`" + c.id + "`"
			if c.name != "" && c.name != c.id {
				label = fmt.Sprintf("%s `%s`", c.name, c.id)
			}
			passedLabels = append(passedLabels, label)
			passedSKs = append(passedSKs, c.sessionKey)
		}
	}
	if s.decDB != nil {
		_ = s.decDB.RecordVoice(agentID, perception.VoiceMomentRecord{
			SimTime:       simMS,
			WallTime:      time.Now().UnixMilli(),
			People:        peopleIDs,
			Moving:        moving,
			Spacing:       spaced,
			Passed:        passedIDs,
			Scores:        scores,
			Answers:       answersLog,
			RubricVersion: rubricVer,
			MS:            time.Since(started).Milliseconds(),
		})
	}
	if len(passedSKs) > 0 {
		mt.SetOfferIfGen(agentID, turnGen, strings.Join(passedLabels, " or "), passedSKs)
	}
}
