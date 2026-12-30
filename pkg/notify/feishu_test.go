package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSendFeishuSignsRequestAndReportsAPIError(t *testing.T) {
	const secret = "test-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected query parameters: %s", r.URL.RawQuery)
		}

		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request body: %v", err)
		} else {
			timestamp, ok := payload["timestamp"].(string)
			if !ok {
				t.Errorf("timestamp has type %T, want string", payload["timestamp"])
			} else if ts, err := strconv.ParseInt(timestamp, 10, 64); err != nil {
				t.Errorf("parse timestamp %q: %v", timestamp, err)
			} else {
				if delta := time.Now().Unix() - ts; delta < -5 || delta > 5 {
					t.Errorf("timestamp %d is not current Unix seconds", ts)
				}
				mac := hmac.New(sha256.New, []byte(fmt.Sprintf("%s\n%s", timestamp, secret)))
				want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
				if payload["sign"] != want {
					t.Errorf("signature = %v, want %s", payload["sign"], want)
				}
			}
		}

		http.Error(w, "test failure", http.StatusBadRequest)
	}))
	defer server.Close()

	err := SendFeishuWithContext(t.Context(), FeishuConfig{
		Enabled:    true,
		Webhook:    server.URL,
		Secret:     secret,
		VerifySign: true,
	}, "", "PromAI", "test", AlertSummary{})
	if err == nil || !strings.Contains(err.Error(), "状态码: 400") {
		t.Fatalf("SendFeishuWithContext() error = %v, want HTTP status error", err)
	}
}

func TestValidateWebhookResponseReportsFeishuAPIError(t *testing.T) {
	err := ValidateWebhookResponse(
		"https://open.feishu.cn/open-apis/bot/v2/hook/test",
		http.StatusOK,
		[]byte(`{"code":19021,"data":{},"msg":"sign match fail or timestamp is not within one hour from current time"}`),
	)
	if err == nil || !strings.Contains(err.Error(), "code=19021") {
		t.Fatalf("ValidateWebhookResponse() error = %v, want Feishu API error code 19021", err)
	}
}
