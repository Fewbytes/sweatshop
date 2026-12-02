package station

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/constitution"
)

const webhookSecret = "hook-secret"

func newTriggerRig(t *testing.T, triggers ...string) *deployRig {
	t.Helper()
	r := newDeployRig(t)
	r.srv.Guard.Constitution.Deploys = constitution.Deploys{Triggers: triggers}
	r.srv.DeployWebhookSecret = webhookSecret
	return r
}

func signedWebhook(t *testing.T, r *deployRig, secret string) int {
	t.Helper()
	body := []byte(`{"ref":"refs/heads/master"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req := httptest.NewRequest(http.MethodPost, deployWebhookPath, bytes.NewReader(body))
	req.Header.Set(webhookSignatureHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	return rec.Code
}

func TestAnyEnabledTriggerNoticesAttestedMasterOnce(t *testing.T) {
	r := newTriggerRig(t, "hook", "webhook", "timer")
	ctx := context.Background()
	r.attest(t, r.master, true)

	if _, err := r.deployer.DeployNotice(ctx, "hook"); err != nil {
		t.Fatal(err)
	}
	if code := signedWebhook(t, r, webhookSecret); code != http.StatusOK {
		t.Fatalf("webhook: %d", code)
	}
	body, err := r.deployer.DeployNotice(ctx, "timer")
	if err != nil || !strings.Contains(string(body), `"new":false`) {
		t.Fatalf("timer after hook: %s %v", body, err)
	}
	f, err := r.srv.Deploy.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Notices) != 1 || f.Notices[0].Commit != r.master || f.Notices[0].Trigger != "hook" {
		t.Fatalf("notices: %+v; want one for %s by hook", f.Notices, r.master)
	}
}

func TestTriggerNoticeRefusals(t *testing.T) {
	r := newTriggerRig(t, "hook")
	ctx := context.Background()

	if _, err := r.deployer.DeployNotice(ctx, "hook"); err == nil || !strings.Contains(err.Error(), "no passing attestation") {
		t.Fatalf("unattested master: %v", err)
	}
	r.attest(t, r.master, true)
	if _, err := r.deployer.DeployNotice(ctx, "timer"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("timer not enabled by the constitution: %v", err)
	}
	if _, err := r.viceroy.DeployNotice(ctx, "hook"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("station token noticed a deploy: %v", err)
	}
	if code := signedWebhook(t, r, webhookSecret); code != http.StatusForbidden {
		t.Fatalf("webhook not enabled: %d, want 403", code)
	}

	if err := r.srv.Guard.Repo.UpdateRef(ctx, "refs/line/andon", r.master, ""); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := r.srv.Guard.Stopped(ctx); id == "" {
		t.Fatal("andon ref does not stop the line")
	}
	if _, err := r.deployer.DeployNotice(ctx, "hook"); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("notice while stopped: %v", err)
	}
	if f, _ := r.srv.Deploy.read(); len(f.Notices) != 0 {
		t.Fatalf("refused notices were recorded: %+v", f.Notices)
	}
}

func TestWebhookRejectsForgedOrMissingSignature(t *testing.T) {
	r := newTriggerRig(t, "webhook")
	r.attest(t, r.master, true)

	if code := signedWebhook(t, r, "wrong-secret"); code != http.StatusUnauthorized {
		t.Fatalf("forged signature: %d, want 401", code)
	}
	req := httptest.NewRequest(http.MethodPost, deployWebhookPath, strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d, want 401", rec.Code)
	}
	r.srv.DeployWebhookSecret = ""
	if code := signedWebhook(t, r, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("no secret configured: %d, want 503", code)
	}
	if f, _ := r.srv.Deploy.read(); len(f.Notices) != 0 {
		t.Fatalf("rejected webhooks were recorded: %+v", f.Notices)
	}
}
