package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQoderModelKeys(t *testing.T) {
	s, err := openStore(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err = s.db.Exec(`INSERT INTO app_settings(key, value) VALUES ('translation_model', '{"model":"deepseek-flash","effort":"low"}')`); err != nil {
		t.Fatal(err)
	}
	app, err := newWebApp(s, &refresher{store: s}, 2, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	app.translator = &translator{
		cli: "test", model: "DeepSeek-Flash", modelsExpire: time.Now().Add(time.Minute),
		models: parseQoderModels("MODEL\r\nAuto\r\nDeepSeek-Flash\r\ndeepseek-flash\r\nMyFlash (deepseek-flash)\r\n"),
	}
	handler := app.routes("", "")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/models", nil))
	for _, want := range []string{
		`沿用默认设置（dfmodel）`, `value="auto">Auto`,
		`value="dfmodel">DeepSeek-Flash（dfmodel）`,
		`value="deepseek-v4.1-flash" selected>deepseek-flash（deepseek-v4.1-flash）`,
		`value="MyFlash">MyFlash（自定义 · deepseek-flash）`,
	} {
		if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), want) {
			t.Errorf("模型管理页状态 %d，缺少 %s", resp.Code, want)
		}
	}
	for submitted, want := range map[string]string{
		"DeepSeek-Flash": "dfmodel", "deepseek-flash": "deepseek-v4.1-flash",
		"dfmodel": "dfmodel", "deepseek-v4.1-flash": "deepseek-v4.1-flash", "MyFlash": "MyFlash", "": "",
	} {
		req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader("model="+submitted+"&effort=low"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp = httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		settings, err := s.translationSettings(t.Context())
		if err != nil || resp.Code != http.StatusSeeOther || settings.Model != want || settings.Effort != "low" {
			t.Fatalf("提交 %q 返回 %d，设置 %+v，预期模型 %q，错误 %v", submitted, resp.Code, settings, want, err)
		}
	}
}

func TestQoderCLIOutput(t *testing.T) {
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		stdout, stderr string
		runErr         error
		want, wantErr  string
	}{
		{`{"type":"result","is_error":true,"result":"Ambiguous model \"deepseek-flash\". Specify a model key: dfmodel, deepseek-v4.1-flash."}`, "warning", failed, "", "模型管理"},
		{`{"is_error":true,"result":"Not logged in"}`, "", failed, "", "Not logged in"},
		{"", "CLI unavailable", failed, "", "CLI unavailable"},
		{`{"result":"partial"}`, "interrupted", failed, "", "interrupted"},
		{"notice\n" + `{"result":"ok"}`, "", nil, "ok", ""},
	} {
		got, err := parseCLIOutput([]byte(tc.stdout), []byte(tc.stderr), tc.runErr)
		if got != tc.want || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("解析 %s 得到 %q 和 %v，预期 %q 和 %q", tc.stdout, got, err, tc.want, tc.wantErr)
		}
	}
}
