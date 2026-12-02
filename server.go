package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

//go:embed web/*.html web/static
var webFiles embed.FS

type webApp struct {
	store    *store
	worker   *refresher
	views    *template.Template
	assets   fs.FS
	limit    int
	location *time.Location
}

type feedGroup struct {
	Name  string
	Feeds []feed
}

type articleDay struct {
	Label   string
	Entries []entry
}

type page struct {
	Mode      string
	Title     string
	Filter    articleFilter
	Groups    []feedGroup
	Days      []articleDay
	FeedCount int
	Unread    int
	Total     int
	Starred   int
	Pending   int
	LastCheck int64
	Interval  string

	ShowArticle bool
	Article     entry
	ArticleHTML template.HTML
	Selected    int64
	Feed        feed
	Confirm     bool
	HasNext     bool
	Notice      string
	Error       string
}

func newWebApp(s *store, r *refresher, limit int, location *time.Location) (*webApp, error) {
	funcs := template.FuncMap{
		"reader": readerURL,
		"teaser": func(summary string) string {
			short := trimRunes(summary, 80)
			if len(short) < len(summary) {
				return short + "…"
			}
			return short
		},
		"day": func(timestamp int64) string {
			return time.Unix(timestamp, 0).In(location).Format("2006年1月2日")
		},
		"clock": func(timestamp int64) string {
			return time.Unix(timestamp, 0).In(location).Format("15:04")
		},
		"dateTime": func(timestamp int64) string {
			return time.Unix(timestamp, 0).In(location).Format("2006-01-02 15:04")
		},
		"iso": func(timestamp int64) string {
			return time.Unix(timestamp, 0).In(location).Format(time.RFC3339)
		},
		"initial": func(name string) string {
			for _, letter := range strings.TrimSpace(name) {
				return strings.ToUpper(string(letter))
			}
			return "R"
		},
		"prev": func(filter articleFilter) string {
			filter.Page--
			return readerURL(filter, 0)
		},
		"next": func(filter articleFilter) string {
			filter.Page++
			return readerURL(filter, 0)
		},
	}
	views, err := template.New("mint").Funcs(funcs).ParseFS(webFiles, "web/*.html")
	if err != nil {
		return nil, fmt.Errorf("加载界面: %w", err)
	}
	assets, err := fs.Sub(webFiles, "web/static")
	if err != nil {
		return nil, err
	}
	return &webApp{store: s, worker: r, views: views, assets: assets, limit: limit, location: location}, nil
}

func (a *webApp) routes(user, passphrase string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.reader)
	mux.HandleFunc("GET /status", a.status)
	mux.HandleFunc("POST /refresh", a.refresh)
	mux.HandleFunc("POST /articles/{id}/state", a.articleState)
	mux.HandleFunc("GET /subscriptions", a.subscriptions)
	mux.HandleFunc("GET /subscriptions/new", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/new", a.addFeed)
	mux.HandleFunc("GET /subscriptions/import", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/import", a.importFeeds)
	mux.HandleFunc("GET /subscriptions/export", a.exportFeeds)
	mux.HandleFunc("GET /subscriptions/{id}", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/{id}", a.updateFeed)
	mux.HandleFunc("POST /subscriptions/{id}/delete", a.deleteFeed)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(a.assets)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.store.db.PingContext(r.Context()); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})

	protected := http.NewCrossOriginProtection().Handler(mux)
	wantUser, wantPass := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(passphrase))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: http:; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if passphrase != "" && r.URL.Path != "/healthz" {
			u, p, ok := r.BasicAuth()
			gotUser, gotPass := sha256.Sum256([]byte(u)), sha256.Sum256([]byte(p))
			if !ok || (subtle.ConstantTimeCompare(gotUser[:], wantUser[:])&subtle.ConstantTimeCompare(gotPass[:], wantPass[:])) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="Mint RSS", charset="UTF-8"`)
				http.Error(w, "需要登录", http.StatusUnauthorized)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "private, max-age=3600")
		}
		protected.ServeHTTP(w, r)
	})
}

func (a *webApp) library(r *http.Request) (page, error) {
	feeds, err := a.store.feeds(r.Context())
	if err != nil {
		return page{}, err
	}
	data := page{FeedCount: len(feeds), Interval: a.worker.interval.String()}
	if a.worker.interval%time.Minute == 0 {
		data.Interval = fmt.Sprintf("%d 分钟", a.worker.interval/time.Minute)
	}
	now := time.Now().Unix()
	for _, f := range feeds {
		if len(data.Groups) == 0 || data.Groups[len(data.Groups)-1].Name != f.Group {
			data.Groups = append(data.Groups, feedGroup{Name: f.Group})
		}
		group := &data.Groups[len(data.Groups)-1]
		group.Feeds = append(group.Feeds, f)
		data.Unread += f.Unread
		data.Total += f.Total
		data.LastCheck = max(data.LastCheck, f.LastChecked)
		if f.NextFetch <= now {
			data.Pending++
		}
	}
	err = a.store.db.QueryRowContext(r.Context(), "SELECT count(*) FROM articles WHERE is_starred=1").Scan(&data.Starred)
	return data, err
}

func (a *webApp) reader(w http.ResponseWriter, r *http.Request) {
	data, err := a.library(r)
	if err != nil {
		webError(w, r, err)
		return
	}
	params := r.URL.Query()
	filter := readFilter(params)
	data.Mode, data.Title = "reader", "全部文章"
	switch filter.View {
	case "unread":
		data.Title = "未读"
	case "starred":
		data.Title = "收藏"
	}
	if filter.FeedID > 0 {
		for _, group := range data.Groups {
			for _, f := range group.Feeds {
				if f.ID == filter.FeedID {
					data.Feed, data.Title = f, f.Label()
				}
			}
		}
		if data.Feed.ID == 0 {
			http.NotFound(w, r)
			return
		}
	}
	articles, total, pageIndex, err := a.store.articles(r.Context(), filter)
	if err != nil {
		webError(w, r, err)
		return
	}
	filter.Page = pageIndex
	data.Filter, data.Total = filter, total
	data.HasNext = filter.Page < (total+pageSize-1)/pageSize
	if filter.Query != "" {
		data.Title = "搜索结果"
	}

	now := time.Now().In(a.location)
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	for _, p := range articles {
		date := time.Unix(p.SortDate, 0).In(a.location)
		label := date.Format("2006年1月2日")
		switch date.Format(time.DateOnly) {
		case today:
			label = "今天"
		case yesterday:
			label = "昨天"
		default:
			if date.Year() == now.Year() {
				label = date.Format("1月2日")
			}
		}
		if len(data.Days) == 0 || data.Days[len(data.Days)-1].Label != label {
			data.Days = append(data.Days, articleDay{Label: label})
		}
		day := &data.Days[len(data.Days)-1]
		day.Entries = append(day.Entries, p)
	}

	id := positiveID(params.Get("article"))
	data.ShowArticle = id > 0
	if id == 0 && len(articles) > 0 {
		id = articles[0].ID
	}
	if id > 0 {
		detail, err := a.store.article(r.Context(), id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			webError(w, r, err)
			return
		}
		if detail.ID > 0 && (filter.FeedID == 0 || detail.FeedID == filter.FeedID) {
			data.Selected, data.Article = id, detail
			data.ArticleHTML = template.HTML(detail.Content) // 正文在写入 SQLite 前经过 HTML 白名单处理。
		} else {
			data.ShowArticle = false
		}
	}
	data.Notice = notice(params)
	a.render(w, r, data, http.StatusOK)
}

func (a *webApp) subscriptions(w http.ResponseWriter, r *http.Request) {
	data, err := a.library(r)
	if err != nil {
		webError(w, r, err)
		return
	}
	data.Mode, data.Title = "manage", "订阅管理"
	switch r.URL.Path {
	case "/subscriptions/new":
		data.Mode, data.Title = "new", "添加订阅"
		data.Feed.Limit = a.limit
	case "/subscriptions/import":
		data.Mode, data.Title = "import", "导入与导出"
	case "/subscriptions":
	default:
		id := positiveID(r.PathValue("id"))
		for _, g := range data.Groups {
			for _, f := range g.Feeds {
				if f.ID == id {
					data.Feed = f
				}
			}
		}
		if data.Feed.ID == 0 {
			http.NotFound(w, r)
			return
		}
		data.Mode, data.Title = "settings", "订阅设置"
		data.Confirm = r.URL.Query().Get("confirm") == "1"
	}
	data.Notice = notice(r.URL.Query())
	a.render(w, r, data, http.StatusOK)
}

func (a *webApp) addFeed(w http.ResponseWriter, r *http.Request) {
	a.saveFeed(w, r, false)
}

func (a *webApp) updateFeed(w http.ResponseWriter, r *http.Request) {
	a.saveFeed(w, r, true)
}

func (a *webApp) saveFeed(w http.ResponseWriter, r *http.Request, existing bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 24<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取订阅设置", http.StatusBadRequest)
		return
	}
	id := positiveID(r.PathValue("id"))
	f := feed{ID: id, URL: strings.TrimSpace(r.PostForm.Get("url")), Name: trimRunes(r.PostForm.Get("name"), 160)}
	group := strings.Split(strings.ReplaceAll(r.PostForm.Get("group"), groupSeparator, "/"), "/")
	parts := group[:0]
	for _, label := range group {
		if label = trimRunes(label, 160); label != "" {
			parts = append(parts, label)
		}
	}
	f.Group = trimRunes(strings.Join(parts, groupSeparator), 600)
	f.Limit, _ = strconv.Atoi(r.PostForm.Get("limit"))
	if existing && id == 0 {
		http.NotFound(w, r)
		return
	}
	mode, title := "new", "添加订阅"
	redirect := "/?notice=added"
	if existing {
		mode, title = "settings", "订阅设置"
		redirect = fmt.Sprintf("/subscriptions/%d?notice=saved", id)
	}
	problem := ""
	if !existing {
		normalized, err := normalizeFeedURL(f.URL)
		if err != nil {
			problem = err.Error()
		} else {
			f.URL = normalized
		}
	}
	if f.Limit < 1 || f.Limit > maxFetchLimit {
		problem = fmt.Sprintf("每次抓取上限必须为 1 到 %d 的整数", maxFetchLimit)
	}
	if problem == "" {
		if existing {
			if err := a.store.updateFeed(r.Context(), f); err != nil {
				webError(w, r, err)
				return
			}
		} else {
			count, err := a.store.addFeeds(r.Context(), []feed{f})
			if err != nil {
				webError(w, r, err)
				return
			}
			if count == 0 {
				problem = "这条地址已经订阅，可在订阅管理中调整设置"
			}
		}
	}
	if problem != "" {
		data, err := a.library(r)
		if err != nil {
			webError(w, r, err)
			return
		}
		if existing {
			for _, g := range data.Groups {
				for _, saved := range g.Feeds {
					if saved.ID == f.ID {
						f.URL, f.Title, f.Total, f.Unread = saved.URL, saved.Title, saved.Total, saved.Unread
						f.LastChecked, f.LastError, f.LastSuccess = saved.LastChecked, saved.LastError, saved.LastSuccess
					}
				}
			}
		}
		data.Mode, data.Title, data.Feed, data.Error = mode, title, f, problem
		a.render(w, r, data, http.StatusUnprocessableEntity)
		return
	}
	a.worker.notify()
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

func (a *webApp) deleteFeed(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("confirm") != "yes" {
		http.Error(w, "请先确认删除订阅", http.StatusBadRequest)
		return
	}
	if err := a.store.deleteFeed(r.Context(), positiveID(r.PathValue("id"))); err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, "/subscriptions?notice=deleted", http.StatusSeeOther)
}

func (a *webApp) importFeeds(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOPMLBytes+64<<10)
	var reader io.ReadCloser
	problem := ""
	if err := r.ParseMultipartForm(maxOPMLBytes); err != nil {
		problem = "请选择有效的 OPML 文件，文件大小上限为 4 MiB"
	} else {
		defer r.MultipartForm.RemoveAll()
		file, header, err := r.FormFile("opml")
		if err == nil {
			defer file.Close()
		}
		if err != nil || header.Size > maxOPMLBytes {
			problem = "请选择有效的 OPML 文件，文件大小上限为 4 MiB"
		} else {
			reader = file
		}
	}
	if problem == "" {
		feeds, invalid, err := parseOPML(reader, a.limit)
		if err != nil {
			problem = err.Error()
		} else {
			added, err := a.store.addFeeds(r.Context(), feeds)
			if err != nil {
				webError(w, r, err)
				return
			}
			a.worker.notify()
			redirect := fmt.Sprintf("/?notice=imported&added=%d&duplicate=%d&invalid=%d", added, len(feeds)-added, invalid)
			http.Redirect(w, r, redirect, http.StatusSeeOther)
			return
		}
	}
	data, err := a.library(r)
	if err != nil {
		webError(w, r, err)
		return
	}
	data.Mode, data.Title, data.Error = "import", "导入与导出", problem
	a.render(w, r, data, http.StatusUnprocessableEntity)
}

func (a *webApp) exportFeeds(w http.ResponseWriter, r *http.Request) {
	feeds, err := a.store.feeds(r.Context())
	if err != nil {
		webError(w, r, err)
		return
	}
	document, err := encodeOPML(feeds)
	if err != nil {
		webError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mint-rss.opml"`)
	w.Write(document)
}

func (a *webApp) refresh(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取刷新范围", http.StatusBadRequest)
		return
	}
	filter := readFilter(r.PostForm)
	if err := a.store.enqueue(r.Context(), filter.FeedID); err != nil {
		webError(w, r, err)
		return
	}
	a.worker.notify()
	path := readerURL(filter, positiveID(r.PostForm.Get("article")))
	switch r.PostForm.Get("section") {
	case "manage":
		path = "/subscriptions"
	case "settings":
		if filter.FeedID > 0 {
			path = fmt.Sprintf("/subscriptions/%d", filter.FeedID)
		}
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	http.Redirect(w, r, path+separator+"notice=refresh", http.StatusSeeOther)
}

func (a *webApp) articleState(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取文章状态", http.StatusBadRequest)
		return
	}
	id := positiveID(r.PathValue("id"))
	field, value := r.PostForm.Get("field"), r.PostForm.Get("value")
	if (value != "0" && value != "1") || (field != "read" && field != "star") {
		http.Error(w, "文章状态无效", http.StatusBadRequest)
		return
	}
	if err := a.store.articleState(r.Context(), id, field, value == "1"); err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, readerURL(readFilter(r.PostForm), id), http.StatusSeeOther)
}

func (a *webApp) status(w http.ResponseWriter, r *http.Request) {
	pending, checked, err := a.store.status(r.Context(), time.Now().Unix())
	if err != nil {
		webError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err = json.NewEncoder(w).Encode(struct {
		Pending int `json:"pending"`
		Checked int `json:"checked"`
	}{pending, checked}); err != nil {
		slog.Debug("刷新状态响应中断", "error", err)
	}
}

func (a *webApp) render(w http.ResponseWriter, r *http.Request, data page, status int) {
	var output bytes.Buffer
	if err := a.views.ExecuteTemplate(&output, "page", data); err != nil {
		webError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := output.WriteTo(w); err != nil {
		slog.Debug("页面响应中断", "error", err)
	}
}

func webError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	slog.Error("处理请求失败", "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "暂时无法读取或保存数据，请稍后重试", http.StatusInternalServerError)
}

func readFilter(params url.Values) articleFilter {
	filter := articleFilter{FeedID: positiveID(params.Get("feed")), Query: trimRunes(params.Get("q"), 120), Page: 1}
	switch params.Get("view") {
	case "unread", "starred":
		filter.View = params.Get("view")
	}
	if n, err := strconv.Atoi(params.Get("page")); err == nil && n > 0 {
		filter.Page = n
	}
	return filter
}

func readerURL(filter articleFilter, id int64) string {
	params := make(url.Values)
	if filter.View != "" {
		params.Set("view", filter.View)
	}
	if filter.FeedID > 0 {
		params.Set("feed", strconv.FormatInt(filter.FeedID, 10))
	}
	if filter.Query != "" {
		params.Set("q", filter.Query)
	}
	if filter.Page > 1 {
		params.Set("page", strconv.Itoa(filter.Page))
	}
	if id > 0 {
		params.Set("article", strconv.FormatInt(id, 10))
	}
	if len(params) == 0 {
		return "/"
	}
	return "/?" + params.Encode()
}

func positiveID(raw string) int64 {
	id, _ := strconv.ParseInt(raw, 10, 64)
	return max(0, id)
}

func notice(params url.Values) string {
	switch params.Get("notice") {
	case "imported":
		return fmt.Sprintf("新增 %d 个订阅，跳过 %d 个重复地址和 %d 个无效或不支持的来源。",
			positiveID(params.Get("added")), positiveID(params.Get("duplicate")), positiveID(params.Get("invalid")))
	case "added":
		return "已添加订阅。文章将在首次刷新后出现。"
	case "refresh":
		return "已请求刷新。"
	case "saved":
		return "订阅设置已保存。"
	case "deleted":
		return "订阅已删除。"
	default:
		return ""
	}
}
