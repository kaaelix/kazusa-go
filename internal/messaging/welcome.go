package messaging

import "fmt"

// SendWelcomeOnce mirrors `sendWelcome` in kazusa-ref `messaging/welcome.ts`:
// only sends if the user has no chats anywhere in the message DB yet.
func SendWelcomeOnce(db *MessageDB, agentID, agentName, userID string, messages []string, simTimeMS int64) (bool, error) {
	if db == nil || len(messages) == 0 {
		return false, nil
	}
	chats, err := db.ListChatsForUser(userID)
	if err != nil {
		return false, err
	}
	if len(chats) > 0 {
		return false, nil
	}
	chatID := ConversationID("direct", []string{agentID, userID})
	for i, text := range messages {
		_, err := db.Append(StoredMessage{
			ID:         fmt.Sprintf("welcome:%d", i),
			ChatID:     chatID,
			Sender:     agentID,
			SenderName: agentName,
			Text:       text,
			Type:       "speech",
			Timestamp:  simTimeMS + int64(i*1000),
			Audience:   []string{agentID, userID},
		})
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
