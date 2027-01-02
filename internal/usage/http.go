package usage

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

const (
	DefaultDays = 30
	MaxDays     = 3650
)

type SessionsUsageResult struct {
	StartDate    string `json:"startDate"`
	EndDate      string `json:"endDate"`
	Totals       any    `json:"totals"`
	CacheStatus  string `json:"cacheStatus,omitempty"`
	SessionCount int    `json:"sessionCount"`
	Messages     any    `json:"messages"`
	ByAgent      any    `json:"byAgent"`
	ByModel      any    `json:"byModel"`
	Daily        any    `json:"daily"`
}

type UsageResponse struct {
	StartDate    string `json:"startDate"`
	EndDate      string `json:"endDate"`
	Totals       any    `json:"totals"`
	SessionCount int    `json:"sessionCount"`
	Messages     any    `json:"messages"`
	ByAgent      any    `json:"byAgent"`
	ByModel      any    `json:"byModel"`
	Daily        any    `json:"daily"`
	Partial      bool   `json:"partial"`
}

// ToUsageResponse mirrors `toUsageResponse` in kazusa-ref `usage/http.ts`.
func ToUsageResponse(res SessionsUsageResult) UsageResponse {
	status := res.CacheStatus
	if status == "" {
		status = "fresh"
	}
	byAgent := res.ByAgent
	if byAgent == nil {
		byAgent = []any{}
	}
	byModel := res.ByModel
	if byModel == nil {
		byModel = []any{}
	}
	daily := res.Daily
	if daily == nil {
		daily = []any{}
	}
	return UsageResponse{
		StartDate:    res.StartDate,
		EndDate:      res.EndDate,
		Totals:       res.Totals,
		SessionCount: res.SessionCount,
		Messages:     res.Messages,
		ByAgent:      byAgent,
		ByModel:      byModel,
		Daily:        daily,
		Partial:      status != "fresh",
	}
}

// RegisterHTTP mounts `GET /kazusa/usage?days=N` mirroring `registerUsageHttp` in `usage/http.ts`.
func RegisterHTTP(mux *http.ServeMux, fetch func(startDate, endDate string) (SessionsUsageResult, error)) {
	mux.HandleFunc("GET /kazusa/usage", func(w http.ResponseWriter, r *http.Request) {
		days := DefaultDays
		if raw := r.URL.Query().Get("days"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n != 0 {
				days = n
			}
		}
		if days < 1 {
			days = 1
		}
		if days > MaxDays {
			days = MaxDays
		}
		now := time.Now().UTC()
		start := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
		end := now.Format("2006-01-02")
		res, err := fetch(start, end)
		if err != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(ToUsageResponse(res))
	})
}
