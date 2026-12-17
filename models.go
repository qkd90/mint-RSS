package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	modelListTimeout = 12 * time.Second
	maxModelContext  = 1000000
)

var qoderModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/+@-]{0,159}$`)

var qoderEfforts = []modelOption{
	{Value: "off", Label: "关闭"},
	{Value: "auto", Label: "自动"},
	{Value: "low", Label: "低"},
	{Value: "medium", Label: "中"},
	{Value: "high", Label: "高"},
	{Value: "xhigh", Label: "极高"},
	{Value: "max", Label: "最大"},
}

type translationSettings struct {
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
}

type modelOption struct {
	Value         string
	Label         string
	ProviderModel string
}

type modelManagement struct {
	Settings      translationSettings
	Options       []modelOption
	Efforts       []modelOption
	DefaultModel  string
	Unavailable   string
	MissingModel  bool
	CanAuthorize  bool
	Authorization string
	MaxContext    int
}

// --list-models 只返回内置模型的显示名，-m 匹配时却忽略大小写。
// 保留旧设置中名称的大小写，分别对应两个模型的唯一标识。
func qoderModelKey(name string) string {
	switch name {
	case "DeepSeek-Flash":
		return "dfmodel"
	case "deepseek-flash":
		return "deepseek-v4.1-flash"
	default:
		return name
	}
}

func (s *store) translationSettings(ctx context.Context) (translationSettings, error) {
	var settings translationSettings
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key='translation_model'`).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	err = json.Unmarshal([]byte(data), &settings)
	settings.Model = qoderModelKey(settings.Model)
	return settings, err
}

func (t *translator) defaultModel() string {
	if t == nil {
		return ""
	}
	if t.model != "" {
		return t.model
	}
	if model := os.Getenv("QODERCN_MODEL"); qoderModelID.MatchString(model) {
		return model
	}
	configDir := os.Getenv("QODERCN_CONFIG_DIR")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		configDir = filepath.Join(home, ".qoder-cn")
	} else if !filepath.IsAbs(configDir) {
		configDir = filepath.Join(os.TempDir(), configDir)
	}
	file, err := os.Open(filepath.Join(configDir, "settings.json"))
	if os.IsNotExist(err) {
		return "Auto"
	}
	if err != nil {
		return ""
	}
	defer file.Close()
	// 只取用于显示的模型名，其余 CLI 配置由 Qoder 自己管理。
	var settings struct {
		Model struct {
			Name string `json:"name"`
		} `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(file, 4<<20)).Decode(&settings); err != nil {
		return ""
	}
	if settings.Model.Name == "" {
		return "Auto"
	}
	if qoderModelID.MatchString(settings.Model.Name) {
		return settings.Model.Name
	}
	return ""
}

func (t *translator) listModels(ctx context.Context, refresh bool) ([]modelOption, error) {
	if !t.available() {
		return nil, errors.New("没有找到 Qoder CN CLI")
	}
	t.modelsMu.Lock()
	defer t.modelsMu.Unlock()
	if !refresh && len(t.models) > 0 && time.Now().Before(t.modelsExpire) {
		return t.models, nil
	}
	ctx, cancel := context.WithTimeout(ctx, modelListTimeout)
	defer cancel()
	cmd := t.command(ctx, []string{"--list-models"})
	cmd.Dir = os.TempDir()
	cmd.Env = append(cliEnv(), "NO_COLOR=1")
	cmd.SysProcAttr = cliSysProcAttr()
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("查询 Qoder CN 模型列表超时")
		}
		var exit *os.PathError
		if errors.As(err, &exit) {
			return nil, errors.New("无法启动 Qoder CN CLI")
		}
		return nil, errors.New("无法获取 Qoder CN 模型列表，请检查登录状态后重试")
	}
	models := parseQoderModels(string(output))
	if len(models) == 0 {
		return nil, errors.New("Qoder CN 暂未返回可用模型")
	}
	t.models, t.modelsExpire = models, time.Now().Add(time.Minute)
	return models, nil
}

func parseQoderModels(output string) []modelOption {
	var models []modelOption
	foundHeader := false
	seen := make(map[string]bool)
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)
		if !foundHeader {
			foundHeader = line == "MODEL"
			continue
		}
		name, provider, custom := strings.Cut(line, " (")
		if custom {
			provider = strings.TrimSuffix(provider, ")")
			if !strings.HasSuffix(line, ")") || !qoderModelID.MatchString(provider) {
				continue
			}
		}
		if !qoderModelID.MatchString(name) || len(models) >= 200 {
			continue
		}
		id := name
		if !custom && name == "Auto" {
			id = "auto"
		} else if key := qoderModelKey(name); !custom && key != name {
			id = key
			name += "（" + key + "）"
		}
		// 自定义模型 ID 区分大小写，显示其底层模型以区别同名的内置模型。
		if !seen[id] {
			seen[id] = true
			models = append(models, modelOption{Value: id, Label: name, ProviderModel: provider})
		}
	}
	return models
}

func (a *webApp) models(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	settings, err := a.store.translationSettings(ctx)
	if err != nil {
		webError(w, r, err)
		return
	}
	signedIn, _ := ctx.Value(browserSession{}).(bool)
	data := modelManagement{
		Settings: settings, Efforts: qoderEfforts, MaxContext: maxModelContext,
		DefaultModel: qoderModelKey(a.translator.defaultModel()), CanAuthorize: signedIn && a.translator.available(),
	}
	status := http.StatusOK
	var formError string
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "无法读取模型设置", http.StatusBadRequest)
			return
		}
	}
	if r.Method == http.MethodPost && r.PostForm.Get("action") == "authorize" {
		if !data.CanAuthorize {
			http.Error(w, "请登录 Mint RSS 后再连接 Qoder CN", http.StatusForbidden)
			return
		}
		data.Authorization, err = a.translator.loginURL(ctx)
		if err != nil {
			formError, status = "暂时无法打开 Qoder CN 授权，请稍后重试", http.StatusBadGateway
		}
	}
	data.Options, err = a.translator.listModels(ctx, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		data.Unavailable = err.Error()
	}
	if r.Method == http.MethodPost && r.PostForm.Get("action") != "authorize" {
		// 浏览器不会提交被禁用的已保存选项，保留它，避免下次翻译意外切回默认模型。
		if r.PostForm.Has("model") {
			data.Settings.Model = qoderModelKey(strings.TrimSpace(r.PostForm.Get("model")))
		}
		data.Settings.Effort = r.PostForm.Get("effort")
		var windowErr error
		data.Settings.ContextWindow = 0
		if window := strings.TrimSpace(r.PostForm.Get("context_window")); window != "" {
			data.Settings.ContextWindow, windowErr = strconv.Atoi(window)
			if data.Settings.ContextWindow < 1 {
				windowErr = errors.New("上下文窗口必须为正整数")
			}
		}
		switch {
		case data.Settings.Model != "" && data.Settings.Model != settings.Model && !slices.ContainsFunc(data.Options, func(option modelOption) bool { return option.Value == data.Settings.Model }):
			data.Settings.Model = settings.Model
			formError = "请选择当前列表里的 Qoder CN 模型"
		case data.Settings.Effort != "" && !slices.ContainsFunc(qoderEfforts, func(option modelOption) bool { return option.Value == data.Settings.Effort }):
			formError = "请选择有效的思考强度"
		case windowErr != nil || data.Settings.ContextWindow > maxModelContext:
			formError = "上下文窗口可留空，或填写 1 至 1000000 之间的整数"
		default:
			value, err := json.Marshal(data.Settings)
			if err != nil {
				webError(w, r, err)
				return
			}
			if _, err := a.store.db.ExecContext(ctx, `
INSERT INTO app_settings(key, value) VALUES ('translation_model', ?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(value)); err != nil {
				webError(w, r, err)
				return
			}
			http.Redirect(w, r, withNotice("/models", "model-saved"), http.StatusSeeOther)
			return
		}
		status = http.StatusBadRequest
	}
	data.MissingModel = data.Settings.Model != "" && qoderModelID.MatchString(data.Settings.Model) &&
		!slices.ContainsFunc(data.Options, func(option modelOption) bool { return option.Value == data.Settings.Model })
	view, err := a.library(r)
	if err != nil {
		webError(w, r, err)
		return
	}
	view.Mode, view.Title, view.ModelManagement = "models", "模型管理", data
	view.Error, view.Notice = formError, notice(r.URL.Query())
	a.render(w, r, view, status)
}
