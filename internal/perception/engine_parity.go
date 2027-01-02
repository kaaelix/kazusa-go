package perception

import "fmt"

// WorthKeeping mirrors `worthKeeping` in kazusa-ref `perception/perception.ts`.
func WorthKeeping(
	agentID string,
	action string,
	tunedOut string,
	heard []PendingItem,
	task *DecisionActivity,
	simTime int64,
	wallTime int64,
	chatIDOf func(agentID, sessionKey string) string,
) *DecisionRecord {
	outcome := ""
	switch action {
	case "IGNORE":
		outcome = "ignored"
	case "DEFER":
		if task != nil {
			outcome = "deferred"
		}
	}
	var lines []PassedLine
	if outcome != "" {
		for _, it := range heard {
			if !it.WorthShowing() {
				continue
			}
			cid := it.SessionKey
			if chatIDOf != nil {
				cid = chatIDOf(agentID, it.SessionKey)
			}
			count := 0
			if len(it.BurstKeys) > 0 {
				count = 1 + len(it.BurstKeys)
			}
			lines = append(lines, PassedLine{
				MessageID: it.ID,
				ChatID:    cid,
				Sender:    it.Sender,
				Excerpt:   ExcerptOf(it.Text),
				Count:     count,
			})
		}
	}
	if len(lines) == 0 && tunedOut == "" {
		return nil
	}
	rec := &DecisionRecord{
		SimTime:  simTime,
		WallTime: wallTime,
		Outcome:  outcome,
		Lines:    lines,
	}
	if tunedOut != "" {
		cid := "agent:" + agentID + ":" + tunedOut
		if chatIDOf != nil {
			cid = chatIDOf(agentID, cid)
		}
		rec.TunedOut = cid
	}
	if task != nil && task.EndAt > simTime {
		cp := *task
		rec.Activity = &cp
	}
	return rec
}

// BatchWithPlayers prioritizes player-sent items when capping batch size/chars,
// while preserving original relative order among selected items.
func BatchWithPlayers(items []PendingItem, maxCount, maxChars int) []PendingItem {
	ordered := make([]PendingItem, 0, len(items))
	for _, it := range items {
		if it.ByPlayer {
			ordered = append(ordered, it)
		}
	}
	for _, it := range items {
		if !it.ByPlayer {
			ordered = append(ordered, it)
		}
	}
	chosen := map[string]bool{}
	chars := 0
	count := 0
	for _, it := range ordered {
		if (maxCount > 0 && count >= maxCount) || (maxChars > 0 && chars+len(it.Text) > maxChars) {
			break
		}
		chosen[StimulusKeySHA256(it.SessionKey, it.ID)] = true
		if !it.Paced {
			count++
		}
		chars += len(it.Text)
	}
	out := make([]PendingItem, 0, len(chosen))
	for _, it := range items {
		if chosen[StimulusKeySHA256(it.SessionKey, it.ID)] {
			out = append(out, it)
		}
	}
	return out
}

// BatchUrgentFirst prioritizes STEER items, then player items, preserving order.
func BatchUrgentFirst(items []PendingItem, maxCount, maxChars int) []PendingItem {
	ordered := make([]PendingItem, 0, len(items))
	for _, it := range items {
		if it.Action == "STEER" {
			ordered = append(ordered, it)
		}
	}
	for _, it := range items {
		if it.Action != "STEER" {
			ordered = append(ordered, it)
		}
	}
	picked := BatchWithPlayers(ordered, maxCount, maxChars)
	chosen := make(map[string]bool, len(picked))
	for _, it := range picked {
		chosen[StimulusKeySHA256(it.SessionKey, it.ID)] = true
	}
	out := make([]PendingItem, 0, len(picked))
	for _, it := range items {
		if chosen[StimulusKeySHA256(it.SessionKey, it.ID)] {
			out = append(out, it)
		}
	}
	return out
}

// NextSilenceLook mirrors `nextLook` in kazusa-ref `perception/perception.ts`.
func NextSilenceLook(item PendingItem, simNowMS int64) PendingItem {
	looks := 0
	msgID := item.ID
	if item.Silence != nil {
		looks = item.Silence.Looks
		msgID = item.Silence.MessageID
	}
	return PendingItem{
		ID:         fmt.Sprintf("silence:%s:%d", msgID, looks+1),
		SessionKey: item.SessionKey,
		Sender:     item.Sender,
		SenderName: item.SenderName,
		Text:       item.Text,
		Timestamp:  simNowMS + FirstSilenceMS,
		Foreseen:   true,
		Silence: &SilenceMeta{
			MessageID: msgID,
			Looks:     looks + 1,
			Since:     simNowMS,
		},
	}
}

// IsCurrentStimulus mirrors `isCurrent` in `perception/perception.ts`.
func IsCurrentStimulus(it PendingItem, taskID, taskEndISO string, taskEndMS, simNowMS int64) bool {
	if it.Idle {
		return it.Resume || taskID == "" || taskEndMS <= simNowMS
	}
	if it.Deadline == nil {
		return true
	}
	return it.Deadline.TaskID == taskID && it.Deadline.EndAt == taskEndISO && taskEndMS <= simNowMS
}

// MootChatter mirrors `mootChatter` in `perception/perception.ts`.
func MootChatter(pending []PendingItem, reserved map[string]bool, simNowMS, staleMS int64) []PendingItem {
	if staleMS <= 0 {
		return nil
	}
	saidAt := func(it PendingItem) int64 {
		if it.BurstAt != 0 {
			return it.BurstAt
		}
		return it.Timestamp
	}
	newest := map[string]PendingItem{}
	for _, it := range pending {
		if !it.IsHuddle() {
			continue
		}
		prev, ok := newest[it.SessionKey]
		if !ok || saidAt(it) >= saidAt(prev) {
			newest[it.SessionKey] = it
		}
	}
	var out []PendingItem
	for _, it := range pending {
		if !it.IsHuddle() {
			continue
		}
		n := newest[it.SessionKey]
		key := StimulusKeySHA256(it.SessionKey, it.ID)
		if (n.ID == it.ID && n.SessionKey == it.SessionKey) || reserved[key] {
			continue
		}
		if simNowMS-saidAt(it) > staleMS {
			out = append(out, it)
		}
	}
	return out
}
