package messaging

import (
	"fmt"
	"strings"
)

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
	var cleaned []string
	for _, m := range messages {
		if t := strings.TrimSpace(m); t != "" {
			cleaned = append(cleaned, t)
			if len(cleaned) >= 9 {
				break
			}
		}
	}
	if len(cleaned) == 0 {
		return false, nil
	}
	chatID, err := CanonicalConversationID(agentID, "agent:"+agentID+":chat:direct:"+userID)
	if err != nil {
		chatID = ConversationID("direct", []string{agentID, userID})
	}
	for i, text := range cleaned {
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
