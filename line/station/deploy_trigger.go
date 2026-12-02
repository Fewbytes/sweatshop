package station

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/constitution"
)

const (
	deployWebhookPath = "/v1/deploy/webhook"
	maxWebhookBody    = 1 << 20
	// webhookSignatureHeader carries "sha256=" and the hex HMAC-SHA256 of the
	// body under the shared secret, as GitHub sends it.
	webhookSignatureHeader = "X-Hub-Signature-256"
	webhookSignaturePrefix = "sha256="
)

// DeployNotice records that a trigger noticed a deployable master. Later
// deploy steps consume the notices; a commit has at most one.
type DeployNotice struct {
	Commit    string    `json:"commit"`
	Trigger   string    `json:"trigger"` // one of constitution.DeployTriggers
	NoticedAt time.Time `json:"noticed_at"`
}

// NoticeDeployable is the one path behind the hook, webhook and timer
// triggers. It fails unless the constitution enables trigger and master is
// attested with the andon clear. It records the notice once per commit and
// reports whether this call was the first to notice it.
func (s *Server) NoticeDeployable(ctx context.Context, trigger string) (DeployNotice, bool, error) {
	if s.Deploy == nil {
		return DeployNotice{}, false, fail(http.StatusServiceUnavailable, "deploy is not configured")
	}
	if !s.Guard.Constitution.Deploys.TriggerEnabled(trigger) {
		return DeployNotice{}, false, fail(http.StatusForbidden, "the constitution does not enable the %q deploy trigger", trigger)
	}
	master, err := s.Guard.Repo.Ref(ctx, s.Guard.Ref)
	if err != nil {
		return DeployNotice{}, false, err
	}
	if err := s.checkDeployable(ctx, master); err != nil {
		return DeployNotice{}, false, err
	}
	notice := DeployNotice{Commit: master, Trigger: trigger, NoticedAt: time.Now().UTC()}
	fresh := true
	err = s.Deploy.update(func(f *deployFile) error {
		for _, n := range f.Notices {
			if n.Commit == master {
				notice, fresh = n, false
				return nil
			}
		}
		f.Notices = append(f.Notices, notice)
		return nil
	})
	return notice, fresh, err
}

// routeDeployNotice handles POST /v1/deploy/notices?trigger=hook|timer, the
// same-host triggers, which authenticate with the deployer token.
func (s *Server) routeDeployNotice(w http.ResponseWriter, r *http.Request, st *Station) (string, error) {
	if err := requireMethod(w, r, http.MethodPost); err != nil {
		return "", err
	}
	if st.Name != deployerName {
		return "", fail(http.StatusForbidden, "only the deployer token may notice a deploy")
	}
	trigger := r.URL.Query().Get("trigger")
	if trigger != constitution.DeployTriggerHook && trigger != constitution.DeployTriggerTimer {
		return "", fail(http.StatusBadRequest, "trigger %q: want %s or %s", trigger, constitution.DeployTriggerHook, constitution.DeployTriggerTimer)
	}
	notice, fresh, err := s.NoticeDeployable(r.Context(), trigger)
	if err != nil {
		return "", err
	}
	writeJSON(w, http.StatusOK, map[string]any{"commit": notice.Commit, "new": fresh})
	return "deploy notice " + notice.Commit, nil
}

// serveDeployWebhook handles POST /v1/deploy/webhook. The body is only a
// nudge: it must carry a valid signature, but the commit deployed is always
// the line's attested master, never one the sender names.
func (s *Server) serveDeployWebhook(w http.ResponseWriter, r *http.Request) (string, error) {
	if err := requireMethod(w, r, http.MethodPost); err != nil {
		return "", err
	}
	if s.DeployWebhookSecret == "" {
		return "", fail(http.StatusServiceUnavailable, "no deploy webhook secret is configured")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		return "", fail(http.StatusBadRequest, "read webhook body: %v", err)
	}
	sig, ok := strings.CutPrefix(r.Header.Get(webhookSignatureHeader), webhookSignaturePrefix)
	if !ok || !validWebhookSignature(s.DeployWebhookSecret, body, sig) {
		return "", fail(http.StatusUnauthorized, "bad or missing %s", webhookSignatureHeader)
	}
	notice, fresh, err := s.NoticeDeployable(r.Context(), constitution.DeployTriggerWebhook)
	if err != nil {
		return "", err
	}
	writeJSON(w, http.StatusOK, map[string]any{"commit": notice.Commit, "new": fresh})
	return "deploy webhook " + notice.Commit, nil
}

// serveSigned runs the webhook handler and writes its outcome like ServeHTTP.
func (s *Server) serveSigned(w http.ResponseWriter, r *http.Request) {
	outcome, err := s.serveDeployWebhook(w, r)
	if err != nil {
		code := http.StatusInternalServerError
		msg := "internal error"
		var he *httpError
		if errors.As(err, &he) {
			code, msg = he.code, err.Error()
		}
		outcome = fmt.Sprintf("%d %v", code, err)
		writeError(w, code, msg)
	}
	log.Printf("station api: station=- route=%q outcome=%q", r.Method+" "+r.URL.Path, outcome)
}

func validWebhookSignature(secret string, body []byte, hexSig string) bool {
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}
