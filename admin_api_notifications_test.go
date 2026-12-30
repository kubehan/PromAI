package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"PromAI/pkg/database"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestHandleTestNotificationReturnsFeishuDeliveryFailure(t *testing.T) {
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"upstream failure"}`))
	}))
	defer webhook.Close()

	db, err := gorm.Open(sqlite.Open("file:feishu-test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.AutoMigrate(&database.NotificationChannel{}); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}

	originalDB := database.DB
	database.DB = db
	t.Cleanup(func() { database.DB = originalDB })

	configJSON, err := json.Marshal(map[string]any{
		"webhook":     webhook.URL,
		"secret":      "test-secret",
		"verify_sign": true,
	})
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	channel := database.NotificationChannel{
		ChannelType: "feishu",
		Name:        "test Feishu",
		ConfigJSON:  string(configJSON),
	}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatalf("create test notification channel: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/promai/notifications/test", strings.NewReader(`{"id":1}`))
	recorder := httptest.NewRecorder()
	(&AdminAPI{}).handleTestNotification(recorder, req)

	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("response status = %d, want %d; body: %s", recorder.Code, http.StatusBadGateway, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "状态码: 500") {
		t.Fatalf("response body %q does not report the Feishu delivery failure", recorder.Body.String())
	}
}
