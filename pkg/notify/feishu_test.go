package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestFeishuSignedWebhook(t *testing.T) {
	const (
		timestamp int64 = 1599360473
		secret          = "test-secret"
		webhook         = "https://open.feishu.cn/open-apis/bot/v2/hook/test"
	)

	signed, err := FeishuSignedWebhook(webhook, timestamp, secret)
	if err != nil {
		t.Fatalf("FeishuSignedWebhook() error = %v", err)
	}
	parsed, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed webhook: %v", err)
	}

	stringToSign := fmt.Sprintf("%d\n%s", timestamp, secret)
	mac := hmac.New(sha256.New, []byte(stringToSign))
	wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	query := parsed.Query()
	if parsed.Path != "/open-apis/bot/v2/hook/test" {
		t.Errorf("webhook path = %q, want original endpoint path", parsed.Path)
	}
	if query.Get("timestamp") != strconv.FormatInt(timestamp, 10) {
		t.Errorf("timestamp = %q, want %d", query.Get("timestamp"), timestamp)
	}
	if query.Get("sign") != wantSign {
		t.Errorf("signature = %q, want %q", query.Get("sign"), wantSign)
	}
}

func TestSendFeishuWithSignature(t *testing.T) {
	const secret = "test-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timestampText := r.URL.Query().Get("timestamp")
		timestamp, err := strconv.ParseInt(timestampText, 10, 64)
		if err != nil {
			t.Errorf("timestamp %q is not an integer: %v", timestampText, err)
		} else if delta := time.Now().Unix() - timestamp; delta < -5 || delta > 5 {
			t.Errorf("timestamp %d is not current Unix seconds", timestamp)
		}

		stringToSign := fmt.Sprintf("%s\n%s", timestampText, secret)
		mac := hmac.New(sha256.New, []byte(stringToSign))
		wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if got := r.URL.Query().Get("sign"); got != wantSign {
			t.Errorf("signature = %q, want %q", got, wantSign)
		}
		if r.URL.Query().Get("key") != "test-token" {
			t.Errorf("webhook token was not preserved: %s", r.URL.RawQuery)
		}

		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request payload: %v", err)
		} else if _, ok := payload["sign"]; ok {
			t.Error("signature should be sent in the webhook query, not the payload")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer server.Close()

	err := SendFeishuWithContext(t.Context(), FeishuConfig{
		Enabled:    true,
		Webhook:    server.URL + "?key=test-token",
		Secret:     secret,
		VerifySign: true,
	}, "", "PromAI", "test", AlertSummary{})
	if err != nil {
		t.Fatalf("SendFeishuWithContext() error = %v", err)
	}
}

func TestSendFeishuWithSignatureRequiresSecret(t *testing.T) {
	err := SendFeishuWithContext(t.Context(), FeishuConfig{
		Enabled:    true,
		Webhook:    "https://open.feishu.cn/open-apis/bot/v2/hook/test",
		VerifySign: true,
	}, "", "PromAI", "test", AlertSummary{})
	if err == nil {
		t.Fatal("SendFeishuWithContext() succeeded without a secret while signature verification is enabled")
	}
}
