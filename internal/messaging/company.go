package messaging

import (
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

type Company struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	InPerson bool   `json:"inPerson"`
	ByText   bool   `json:"byText"`
}

type CompanyLine struct {
	Sender     string
	SenderName string
	ChatID     string
	Timestamp  int64
}

type CompanyChat struct {
	Kind    string
	Members []string
}

// CompanyIn is a 1:1 port of `companyIn` in kazusa-ref `messaging/company.ts`.
func CompanyIn(agentID string, lines []CompanyLine, chatOf func(chatID string) (CompanyChat, bool)) []Company {
	ordered := append([]CompanyLine(nil), lines...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Timestamp < ordered[j].Timestamp
	})
	spoke := make(map[string]bool)
	for _, l := range ordered {
		if l.Sender == agentID {
			spoke[l.ChatID] = true
		}
	}

	var order []string
	people := make(map[string]*Company)
	meet := func(id, name, kind string) {
		if id == agentID {
			return
		}
		inPerson := kind == "huddle"
		c, ok := people[id]
		if !ok {
			c = &Company{ID: id}
			people[id] = c
			order = append(order, id)
		}
		if name != "" && c.Name == "" {
			c.Name = name
		}
		if inPerson {
			c.InPerson = true
		} else {
			c.ByText = true
		}
	}

	for _, l := range ordered {
		if !spoke[l.ChatID] {
			continue
		}
		chat, ok := chatOf(l.ChatID)
		if !ok {
			continue
		}
		if l.Sender != agentID {
			meet(l.Sender, l.SenderName, chat.Kind)
		} else if chat.Kind == "direct" {
			for _, m := range chat.Members {
				meet(m, "", chat.Kind)
			}
		}
	}

	out := make([]Company, 0, len(order))
	for _, id := range order {
		out = append(out, *people[id])
	}
	return out
}

// FormatCompany mirrors `formatCompany` in kazusa-ref `messaging/company.ts`.
func FormatCompany(list []Company) string {
	parts := make([]string, 0, len(list))
	for _, p := range list {
		who := p.ID
		if strings.HasPrefix(p.ID, "guest:") {
			who = core.PersonLabel(p.Name, p.ID)
		}
		how := "by text"
		if p.InPerson && p.ByText {
			how = "in person and by text"
		} else if p.InPerson {
			how = "in person"
		}
		parts = append(parts, who+" ("+how+")")
	}
	return strings.Join(parts, ", ")
}
