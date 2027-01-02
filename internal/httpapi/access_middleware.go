package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
)

// AuthViewer mirrors `Viewer` in kazusa-ref `http/helpers.ts:112-115`.
type AuthViewer struct {
	Role   string // "owner" | "collaborator" | "visitor"
	Person *AuthPerson
}

type AuthPerson struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type authViewerCtxKey struct{}

func WithAuthViewer(ctx context.Context, v AuthViewer) context.Context {
	return context.WithValue(ctx, authViewerCtxKey{}, v)
}

func AuthViewerFromContext(ctx context.Context) (AuthViewer, bool) {
	v, ok := ctx.Value(authViewerCtxKey{}).(AuthViewer)
	return v, ok
}

type routePolicy struct {
	Method     string // "GET" | "POST"
	Permission string // "observe" | "play" | "manage"
}

// kazusaRoutes mirrors `KAZUSA_ROUTES` in kazusa-ref `packages/client/src/access.ts:157-267` 1:1.
var kazusaRoutes = map[string]routePolicy{
	"world":                   {"GET", "observe"},
	"clock":                   {"POST", "manage"},
	"milestones":              {"GET", "manage"},
	"machine":                 {"GET", "manage"},
	"characters":              {"GET", "observe"},
	"character":               {"GET", "observe"},
	"agents":                  {"GET", "observe"},
	"chats":                   {"GET", "observe"},
	"messages":                {"GET", "observe"},
	"observe/chats":           {"GET", "observe"},
	"observe/messages":        {"GET", "observe"},
	"events":                  {"GET", "observe"},
	"send":                    {"POST", "play"},
	"sent-picture/upload":     {"POST", "play"},
	"sent-picture/send":       {"POST", "play"},
	"sent-picture/describe":   {"POST", "play"},
	"sent-picture":            {"GET", "observe"},
	"chats/manage":            {"POST", "play"},
	"chats/settings":          {"POST", "manage"},
	"chats/open":              {"POST", "play"},
	"friends":                 {"GET", "observe"},
	"friends/manage":          {"POST", "play"},
	"friends/start":           {"POST", "manage"},
	"bridges":                 {"GET", "manage"},
	"bridges/token":           {"POST", "manage"},
	"bridges/link":            {"POST", "manage"},
	"bridges/account":         {"GET", "play"},
	"bridges/account/code":    {"POST", "play"},
	"bridges/account/unlink":  {"POST", "play"},
	"typing":                  {"POST", "play"},
	"timeline":                {"GET", "observe"},
	"desires":                 {"GET", "observe"},
	"stats":                   {"GET", "observe"},
	"stats/catalog":           {"POST", "manage"},
	"stats/set":               {"POST", "manage"},
	"places":                  {"GET", "observe"},
	"places/edit":             {"POST", "manage"},
	"locations":               {"GET", "observe"},
	"move":                    {"POST", "play"},
	"player":                  {"POST", "play"},
	"player/activity":         {"POST", "play"},
	"player/release":          {"POST", "manage"},
	"character/stage":         {"POST", "manage"},
	"character/create":        {"POST", "manage"},
	"character/delete":        {"POST", "manage"},
	"character/past":          {"GET", "manage"},
	"avatar":                  {"GET", "observe"},
	"sticker":                 {"GET", "observe"},
	"portraits":               {"GET", "observe"},
	"portrait":                {"GET", "observe"},
	"backdrop":                {"GET", "observe"},
	"general":                 {"GET", "manage"},
	"general/save":            {"POST", "manage"},
	"general/picture":         {"GET", "manage"},
	"general/picture/upload":  {"POST", "manage"},
	"general/picture/remove":  {"POST", "manage"},
	"context/settings":        {"GET", "manage"},
	"context/settings/save":   {"POST", "manage"},
	"simulation/settings":     {"GET", "manage"},
	"simulation/settings/save": {"POST", "manage"},
	"models":                  {"GET", "manage"},
	"model":                   {"POST", "manage"},
	"thinking":                {"POST", "manage"},
	"models/decision":         {"GET", "manage"},
	"models/decision/select":  {"POST", "manage"},
	"models/embedding":        {"GET", "manage"},
	"models/embedding/select": {"POST", "manage"},
	"models/picture":          {"GET", "manage"},
	"models/picture/select":   {"POST", "manage"},
	"models/voice":            {"GET", "manage"},
	"models/voice/select":     {"POST", "manage"},
	"voice":                   {"GET", "manage"},
	"voice/record":            {"POST", "manage"},
	"voice/pick":              {"POST", "manage"},
	"voice/describe":          {"POST", "manage"},
	"voice/style":             {"POST", "manage"},
	"voice/delete":            {"POST", "manage"},
	"voice/settings":          {"GET", "manage"},
	"voice/settings/save":     {"POST", "manage"},
	"voice/speak":             {"POST", "observe"},
	"voice/cast":              {"GET", "observe"},
	"providers":               {"GET", "manage"},
	"providers/key":           {"POST", "manage"},
	"providers/custom":        {"POST", "manage"},
	"providers/custom/models": {"POST", "manage"},
	"providers/remove":        {"POST", "manage"},
	"providers/pause":         {"POST", "manage"},
	"brain/abort":             {"POST", "manage"},
	"brain/trace":             {"GET", "observe"},
	"usage":                   {"GET", "manage"},
	"wiki":                    {"GET", "observe"},
	"wiki/page":               {"GET", "observe"},
	"wiki/lint":               {"GET", "observe"},
	"wiki/source":             {"GET", "observe"},
	"wiki/save":               {"POST", "manage"},
	"wiki/delete":             {"POST", "manage"},
	"wiki/form":               {"GET", "manage"},
	"wiki/reach":              {"GET", "observe"},
	"wiki/form/save":          {"POST", "manage"},
	"wiki/character":          {"GET", "observe"},
	"wiki/memory/save":        {"POST", "manage"},
	"wiki/picture":            {"POST", "manage"},
	"wiki/picture/remove":     {"POST", "manage"},
	"wiki/stickers/save":      {"POST", "manage"},
	"wiki/backdrops":          {"GET", "manage"},
}

var rePersonID = regexp.MustCompile(`^user:[a-z0-9][a-z0-9_-]*$`)

func hasRolePermission(role, perm string) bool {
	switch role {
	case "owner":
		return perm == "observe" || perm == "play" || perm == "manage"
	case "collaborator":
		return perm == "observe" || perm == "play"
	case "visitor":
		return perm == "observe"
	default:
		return false
	}
}

func checkBearerToken(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 8 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	got := strings.TrimSpace(auth[7:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func parseViewerPerson(raw string) *AuthPerson {
	if raw == "" {
		return nil
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return nil
	}
	var p AuthPerson
	if err := json.Unmarshal([]byte(decoded), &p); err != nil {
		return nil
	}
	p.Name = strings.TrimSpace(p.Name)
	if len(p.ID) == 0 || len(p.ID) > 100 || !rePersonID.MatchString(p.ID) {
		return nil
	}
	if len(p.Name) == 0 || len(p.Name) > 100 {
		return nil
	}
	return &p
}

// withKazusaAccess enforces `kazusa-ref/src/http/helpers.ts:201-250` + `packages/client/src/access.ts`
// on all `/kazusa/*` endpoints (Bearer token, x-kazusa-role, x-kazusa-person, KAZUSA_AUTH_MODE, and route permissions).
func (s *Server) withKazusaAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/kazusa/") && r.URL.Path != "/saves" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/saves" {
			roleVals := r.Header.Values("X-Kazusa-Role")
			if (s.cfg.OwnerToken != "" || len(roleVals) > 0) && !checkBearerToken(r, s.cfg.OwnerToken) {
				httphelper.SendJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "Unauthorized: Invalid or missing gateway token.",
				})
				return
			}
			mode := strings.TrimSpace(os.Getenv("KAZUSA_AUTH_MODE"))
			if mode == "" {
				mode = "local"
			}
			if mode != "local" && mode != "public" {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
					"error": "Your access does not allow this action.",
				})
				return
			}
			role := "owner"
			if mode == "public" {
				role = "visitor"
			}
			if len(roleVals) == 1 {
				role = strings.TrimSpace(roleVals[0])
			}
			if mode == "public" || role != "owner" {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
					"error": "Your access does not allow this action.",
				})
				return
			}
			next.ServeHTTP(w, r.WithContext(WithAuthViewer(r.Context(), AuthViewer{Role: "owner"})))
			return
		}
		roleVals := r.Header.Values("X-Kazusa-Role")
		if (s.cfg.OwnerToken != "" || len(roleVals) > 0) && !checkBearerToken(r, s.cfg.OwnerToken) {
			httphelper.SendJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "Unauthorized: Invalid or missing gateway token.",
			})
			return
		}
		subpath := strings.TrimPrefix(r.URL.Path, "/kazusa/")
		pol, hasPolicy := kazusaRoutes[subpath]
		if !hasPolicy {
			// Fail closed for any unregistered /kazusa/* subpath; dynamic /kazusa/voice/{id}* and /kazusa/decisions are manage-only.
			if strings.HasPrefix(subpath, "voice/") || subpath == "decisions" || subpath == "saves" {
				pol = routePolicy{Method: r.Method, Permission: "manage"}
				hasPolicy = true
			} else {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
					"error": "Your access does not allow this action.",
				})
				return
			}
		}
		if hasPolicy && r.Method != pol.Method && r.Method != http.MethodOptions {
			w.Header().Set("Allow", pol.Method)
			httphelper.SendJSON(w, http.StatusMethodNotAllowed, map[string]string{
				"error": "Use " + pol.Method + ".",
			})
			return
		}

		if len(roleVals) > 1 || (len(roleVals) == 1 && strings.Contains(roleVals[0], ",")) {
			httphelper.SendJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "Invalid or unsupported viewer identity.",
			})
			return
		}
		mode := strings.TrimSpace(os.Getenv("KAZUSA_AUTH_MODE"))
		if mode == "" {
			mode = "local"
		}
		if mode != "local" && mode != "public" {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
				"error": "Your access does not allow this action.",
			})
			return
		}
		effective := "owner"
		if mode == "public" {
			effective = "visitor"
		}
		if len(roleVals) == 1 {
			effective = strings.TrimSpace(roleVals[0])
		}
		if effective != "owner" && effective != "collaborator" && effective != "visitor" {
			httphelper.SendJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "Invalid or unsupported viewer identity.",
			})
			return
		}
		if mode == "public" {
			effective = "visitor"
		}
		viewer := AuthViewer{Role: effective}
		if effective == "collaborator" {
			p := parseViewerPerson(r.Header.Get("X-Kazusa-Person"))
			if p == nil {
				httphelper.SendJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "Invalid or unsupported viewer identity.",
				})
				return
			}
			// Match kazusa-ref `player.ts:91-97`: collaborator cannot impersonate the world operator's user: ID.
			if opID := s.loadWorldMeta().UserID; opID != "" && p.ID == opID {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{
					"error": "Nobody plays here as that.",
				})
				return
			}
			viewer.Person = p
		}
		if hasPolicy && !hasRolePermission(viewer.Role, pol.Permission) {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
				"error": "Your access does not allow this action.",
			})
			return
		}
		next.ServeHTTP(w, r.WithContext(WithAuthViewer(r.Context(), viewer)))
	})
}
