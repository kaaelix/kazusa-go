package taskman

import (
	"fmt"
	"time"
)

type TaskCategory string

const (
	CatSleeping    TaskCategory = "sleeping"
	CatTraveling   TaskCategory = "traveling"
	CatEating      TaskCategory = "eating"
	CatStudying    TaskCategory = "studying"
	CatWorking     TaskCategory = "working"
	CatSocializing TaskCategory = "socializing"
	CatHavingFun   TaskCategory = "having fun"
	CatMisc        TaskCategory = "miscellaneous"
)

type ActiveTask struct {
	ID          string       `json:"id"`
	Type        TaskCategory `json:"type"`
	Description string       `json:"description"`
	StartedAtMS int64        `json:"startedAtMs"`
	EndAtMS     int64        `json:"endAtMs"`
	DurationMin int          `json:"durationMinutes"`
}

func NewTask(id string, kind TaskCategory, desc string, nowMS int64, durationMinutes int) ActiveTask {
	if durationMinutes < 1 {
		durationMinutes = 15
	}
	return ActiveTask{
		ID:          id,
		Type:        kind,
		Description: desc,
		StartedAtMS: nowMS,
		EndAtMS:     nowMS + int64(durationMinutes)*60_000,
		DurationMin: durationMinutes,
	}
}

func (t ActiveTask) IsFinished(nowMS int64) bool {
	return nowMS >= t.EndAtMS
}

func FormatSimTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("Mon 2006-01-02 15:04")
}

func SummaryLine(t ActiveTask) string {
	return fmt.Sprintf("[%s] %s (until %s)", t.Type, t.Description, FormatSimTime(t.EndAtMS))
}
