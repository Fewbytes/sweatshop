package station

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/Fewbytes/sweatshop/line/linestore"
)

const maxMemoryInsight = 4096

// MemoryNote is the body of POST /v1/memories. Remembering under an existing
// key replaces that memory's insight, which is how the owner updates one.
type MemoryNote struct {
	Key     string `json:"key"`
	Insight string `json:"insight"`
}

// Remember stores insight as bd memory key, replacing any memory with it.
func (b BeadsCards) Remember(ctx context.Context, key, insight string) error {
	_, err := b.bd(ctx, "remember", "--key", key, "--", insight)
	return err
}

// Memories returns `bd memories --json`, narrowed to search when it is not empty.
func (b BeadsCards) Memories(ctx context.Context, search string) (json.RawMessage, error) {
	args := []string{"memories", "--json"}
	if search != "" {
		args = append(args, "--", search)
	}
	return b.bd(ctx, args...)
}

// Forget deletes the bd memory key.
func (b BeadsCards) Forget(ctx context.Context, key string) error {
	_, err := b.bd(ctx, "forget", "--", key)
	return err
}

// routeMemories handles the owner's project memories: GET /v1/memories
// (?search=), POST /v1/memories (remember or update) and POST
// /v1/memories/{key}/forget. Memories live on the line's card store, so no
// other role reaches them.
func (s *Server) routeMemories(w http.ResponseWriter, r *http.Request, st *Station) (string, error) {
	if st.Role != ownerRole {
		return "", fail(http.StatusForbidden, "role %q may not use memories", st.Role)
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/memories"), "/")
	parts := strings.Split(rest, "/")
	var want string
	switch {
	case rest == "" && r.Method == http.MethodGet:
		want = http.MethodGet
	case rest == "":
		want = http.MethodPost
	case len(parts) == 2 && parts[1] == "forget":
		want = http.MethodPost
	default:
		return "", fail(http.StatusNotFound, "no route %s", r.URL.Path)
	}
	if err := requireMethod(w, r, want); err != nil {
		return "", err
	}
	cards, err := s.cards()
	if err != nil {
		return "", err
	}
	ctx := r.Context()
	switch {
	case want == http.MethodGet:
		search := r.URL.Query().Get("search")
		if len(search) > maxTitle || !utf8.ValidString(search) {
			return "", fail(http.StatusBadRequest, "search must be at most %d bytes", maxTitle)
		}
		out, err := cards.Memories(ctx, search)
		if err != nil {
			return "", err
		}
		return "memories", writeRaw(w, out)
	case rest == "":
		var n MemoryNote
		if err := decodeBody(w, r, &n); err != nil {
			return "", err
		}
		if err := validMemoryKey(n.Key); err != nil {
			return "", err
		}
		if strings.TrimSpace(n.Insight) == "" || len(n.Insight) > maxMemoryInsight || !utf8.ValidString(n.Insight) {
			return "", fail(http.StatusBadRequest, "insight must be 1..%d bytes", maxMemoryInsight)
		}
		if err := cards.Remember(ctx, n.Key, n.Insight); err != nil {
			return "", err
		}
		s.recordEvent(ctx, st, linestore.EventRemember, "", n.Key)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return "remember " + n.Key, nil
	}
	if err := validMemoryKey(parts[0]); err != nil {
		return "", err
	}
	if err := cards.Forget(ctx, parts[0]); err != nil {
		return "", err
	}
	s.recordEvent(ctx, st, linestore.EventForget, "", parts[0])
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "forget " + parts[0], nil
}

func validMemoryKey(key string) error {
	if !wordRe.MatchString(key) {
		return fail(http.StatusBadRequest, "invalid memory key %q: use 1..64 of letters, digits and _.:-", key)
	}
	return nil
}
