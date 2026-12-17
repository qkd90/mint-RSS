package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/*.html web/static
var webFiles embed.FS

type webApp struct {
	store  *store
	worker *refresher
	views  *template.Template
	assets fs.FS
	limit  int
	// 打包时注入的版本与构建时间，用于在页面和 /healthz 确认部署生效。
	version string
	builtAt string

	translator      *translator
	translateMu     sync.Mutex
	translationJobs map[int64]translationJob
}

type translationJob struct {
	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
	LoginURL string `json:"login_url,omitempty"`
	finished time.Time
}

type feedGroup struct {
	Name   string
	Feeds  []feed
	Pinned bool
}

type page struct {
	Mode      string
	Title     string
	Filter    articleFilter
	Groups    []feedGroup
	Feeds     []feed
	Articles  []entry
	FeedCount int
	Unread    int
	Total     int
	Starred   int
	Pending   int
	LastCheck int64

	ShowArticle      bool
	Article          entry
	ArticleHTML      template.HTML
	ZhihuLoginURL    string
	Selected         int64
	Feed             feed
	History          historyStatus
	Confirm          bool
	FailedFeeds      []feed
	FailedCount      int
	TimeoutOnly      bool
	HasNext          bool
	PageHasUnread    bool
	NextBatchURL     string
	Notice           string
	Error            string
	CanLogout        bool
	CSRF             string
	BuildVersion     string
	BuildTime        string
	PinnedCollection bool
	OpenSidebar      bool
	CanTranslate     bool
	TranslatedTitle  string
	Translating      []int64
	ModelManagement  modelManagement
}

func newWebApp(s *store, r *refresher, limit int, location *time.Location) (*webApp, error) {
	funcs := template.FuncMap{
		"reader":           readerURL,
		"historyBatchSize": func() int { return historyBatchSize },
		"unreadTarget":     func() int { return unreadTarget },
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
	return &webApp{
		store: s, worker: r, views: views, assets: assets, limit: limit,
		version: buildVersion, builtAt: buildTime,
		translator: newTranslator(), translationJobs: make(map[int64]translationJob),
	}, nil
}

func (a *webApp) routes(user, passphrase string) http.Handler {
	mux := http.NewServeMux()
	auth := newLoginAuth(a, user, passphrase)
	mux.HandleFunc("GET /login", auth.login)
	mux.HandleFunc("POST /login", auth.login)
	mux.HandleFunc("POST /logout", auth.logout)
	mux.HandleFunc("GET /{$}", a.reader)
	mux.HandleFunc("GET /status", a.status)
	mux.HandleFunc("GET "+zhihuRSSPath, a.zhihuAnswersRSS)
	mux.HandleFunc("POST /refresh", a.refresh)
	mux.HandleFunc("POST /articles/read-page", a.readPage)
	mux.HandleFunc("POST /articles/{id}/state", a.articleState)
	mux.HandleFunc("POST /articles/{id}/translate", a.translateArticle)
	mux.HandleFunc("GET /articles/{id}/translation", a.translationStatus)
	mux.HandleFunc("GET /models", a.models)
	mux.HandleFunc("POST /models", a.models)
	mux.HandleFunc("GET /subscriptions", a.subscriptions)
	mux.HandleFunc("GET /subscriptions/new", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/new", a.addFeed)
	mux.HandleFunc("GET /subscriptions/import", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/import", a.importFeeds)
	mux.HandleFunc("GET /subscriptions/export", a.exportFeeds)
	mux.HandleFunc("GET /subscriptions/{id}", a.subscriptions)
	mux.HandleFunc("POST /subscriptions/{id}", a.updateFeed)
	mux.HandleFunc("POST /subscriptions/{id}/delete", a.deleteFeed)
	mux.HandleFunc("POST /subscriptions/{id}/move", a.moveFeed)
	mux.HandleFunc("POST /subscriptions/{id}/pin", a.pinFeed)
	mux.HandleFunc("POST /subscriptions/{id}/history", a.feedHistory)
	mux.HandleFunc("GET /subscriptions/{id}/history", a.feedHistory)
	mux.HandleFunc("POST /subscriptions/pinned-collection", a.createPinnedCollection)
	mux.HandleFunc("POST /subscriptions/delete-timeouts", a.deleteTimeoutFeeds)
	mux.HandleFunc("POST /subscriptions/delete-failed", a.deleteFailedFeeds)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(a.assets)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.store.db.PingContext(r.Context()); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(strings.TrimSpace("ok "+buildVersion+" "+buildTime) + "\n"))
	})

	protected := a.protectForms(auth.protect(mux))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: http:; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("Cache-Control", "no-store")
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
	data := page{Feeds: feeds, FeedCount: len(feeds)}
	var pinned []feed
	for _, f := range feeds {
		if f.PinPosition > 0 {
			pinned = append(pinned, f)
		} else {
			if len(data.Groups) == 0 || data.Groups[len(data.Groups)-1].Name != f.Group {
				data.Groups = append(data.Groups, feedGroup{Name: f.Group})
			}
			group := &data.Groups[len(data.Groups)-1]
			group.Feeds = append(group.Feeds, f)
		}
		data.Unread += f.Unread
		data.Total += f.Total
		data.LastCheck = max(data.LastCheck, f.LastChecked)
		if f.Pending {
			data.Pending++
		}
	}
	if len(pinned) > 0 {
		slices.SortStableFunc(pinned, func(a, b feed) int { return cmp.Compare(b.PinPosition, a.PinPosition) })
		data.Groups = append([]feedGroup{{Name: "置顶", Feeds: pinned, Pinned: true}}, data.Groups...)
	}
	err = a.store.db.QueryRowContext(r.Context(), `SELECT
(SELECT count(*) FROM articles WHERE is_starred=1),
EXISTS (SELECT 1 FROM app_settings WHERE key='pinned_collection')`).Scan(&data.Starred, &data.PinnedCollection)
	return data, err
}

func (a *webApp) reader(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	filter := readFilter(params)
	id := positiveID(params.Get("article"))
	if id > 0 && r.Method == http.MethodGet && !strings.Contains(r.Header.Get("Sec-Purpose"), "prefetch") {
		if err := a.store.recordArticleView(r.Context(), id, filter); err != nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("标记文章已读失败", "article_id", id, "error", err)
		}
	}
	data, err := a.library(r)
	if err != nil {
		webError(w, r, err)
		return
	}
	if filter.View == "read" || filter.View == "archive" {
		filter.Seed = 0
	} else if filter.Seed == 0 {
		filter.Seed = rand.Int64() | 1
	}
	data.Mode, data.Title = "reader", "全部文章"
	switch filter.View {
	case "unread":
		data.Title = "未读"
	case "starred":
		data.Title = "收藏"
	case "read":
		data.Title = "已读"
	case "pinned":
		if !data.PinnedCollection {
			http.NotFound(w, r)
			return
		}
		data.Title = "置顶合集"
	}
	if filter.FeedID > 0 {
		for _, f := range data.Feeds {
			if f.ID == filter.FeedID {
				data.Feed, data.Title = f, f.Label()
				break
			}
		}
		if data.Feed.ID == 0 {
			http.NotFound(w, r)
			return
		}
		if data.Feed.PinPosition > 0 {
			data.History, err = a.store.historyStatus(r.Context(), filter.FeedID)
			if err != nil {
				webError(w, r, err)
				return
			}
		}
	}
	articles, total, pageIndex, err := a.store.articles(r.Context(), filter)
	if err != nil {
		webError(w, r, err)
		return
	}
	filter.Page = pageIndex
	data.Filter, data.Articles, data.Total = filter, articles, total
	data.PageHasUnread = slices.ContainsFunc(articles, func(article entry) bool { return !article.Read })
	data.HasNext = filter.Page < (total+pageSize-1)/pageSize
	if filter.Query != "" {
		data.Title = "搜索结果"
	} else if len(articles) > 0 && filter.FeedID == 0 && filter.View == "" {
		next := filter
		next.Page = 1
		next.Batch++
		data.NextBatchURL = readerURL(next, 0)
	}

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
		inScope := filter.FeedID == 0 || detail.FeedID == filter.FeedID
		if inScope && filter.View == "pinned" {
			inScope = slices.ContainsFunc(data.Feeds, func(f feed) bool { return f.ID == detail.FeedID && f.PinPosition > 0 })
		}
		if detail.ID > 0 && inScope {
			data.Selected, data.Article = id, detail
			data.ArticleHTML = template.HTML(detail.Content) // 正文在写入 SQLite 前经过 HTML 白名单处理。
			data.ZhihuLoginURL = zhihuLoginURL(detail.URL)
			if detail.Translated {
				data.Article.Title, data.TranslatedTitle, _ = strings.Cut(detail.Title, "\n")
			} else {
				data.CanTranslate = a.translator.available() && foreignArticle(detail.Title, translationText(detail))
			}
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
		confirm := r.URL.Query().Get("confirm")
		data.TimeoutOnly = confirm == "timeouts"
		for _, f := range data.Feeds {
			if f.LastError != "" {
				data.FailedCount++
				if confirm == "failed" {
					data.FailedFeeds = append(data.FailedFeeds, f)
				}
			}
		}
		if data.TimeoutOnly {
			data.FailedFeeds, err = a.store.timedOutFeeds(r.Context())
			if err != nil {
				webError(w, r, err)
				return
			}
		}
		data.Confirm = len(data.FailedFeeds) > 0
	default:
		id := positiveID(r.PathValue("id"))
		for _, f := range data.Feeds {
			if f.ID == id {
				data.Feed = f
				break
			}
		}
		if data.Feed.ID == 0 {
			http.NotFound(w, r)
			return
		}
		data.Mode, data.Title = "settings", "订阅设置"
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
			for _, saved := range data.Feeds {
				if saved.ID == f.ID {
					f.URL, f.Title, f.Total, f.Unread = saved.URL, saved.Title, saved.Total, saved.Unread
					f.LastChecked, f.LastError, f.LastSuccess = saved.LastChecked, saved.LastError, saved.LastSuccess
					break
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
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("confirm") != "yes" {
		http.Error(w, "请先确认删除订阅", http.StatusBadRequest)
		return
	}
	if err := a.store.deleteFeed(r.Context(), positiveID(r.PathValue("id"))); err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, "/?notice=deleted", http.StatusSeeOther)
}

func (a *webApp) pinFeed(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取置顶请求", http.StatusBadRequest)
		return
	}
	id, value := positiveID(r.PathValue("id")), r.PostForm.Get("value")
	if id == 0 || (value != "0" && value != "1") {
		http.Error(w, "置顶请求无效", http.StatusBadRequest)
		return
	}
	if err := a.store.setFeedPinned(r.Context(), id, value == "1"); err != nil {
		webError(w, r, err)
		return
	}
	next := cleanNext(r.PostForm.Get("next"))
	if next == "" {
		next = "/"
	}
	message := "pinned"
	if value == "0" {
		message = "unpinned"
	}
	http.Redirect(w, r, withNotice(next, message), http.StatusSeeOther)
}

func (a *webApp) createPinnedCollection(w http.ResponseWriter, r *http.Request) {
	err := a.store.createPinnedCollection(r.Context())
	if errors.Is(err, sql.ErrNoRows) {
		http.Redirect(w, r, "/subscriptions?notice=pin-required", http.StatusSeeOther)
		return
	}
	if err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, "/?view=pinned&notice=pinned-collection", http.StatusSeeOther)
}

func (a *webApp) moveFeed(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取排序请求", http.StatusBadRequest)
		return
	}
	direction := r.PostForm.Get("dir")
	if direction != "up" && direction != "down" {
		http.Error(w, "排序方向无效", http.StatusBadRequest)
		return
	}
	if err := a.store.moveFeed(r.Context(), positiveID(r.PathValue("id")), direction); err != nil {
		webError(w, r, err)
		return
	}
	if r.PostForm.Get("ajax") == "1" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	next := cleanNext(r.PostForm.Get("next"))
	if next == "" {
		next = "/subscriptions"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (a *webApp) deleteTimeoutFeeds(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("confirm") != "yes" {
		http.Error(w, "请先确认删除超时订阅源", http.StatusBadRequest)
		return
	}
	deleted, err := a.store.deleteTimeoutFeeds(r.Context())
	if err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/?notice=timeouts&deleted=%d", deleted), http.StatusSeeOther)
}

func (a *webApp) deleteFailedFeeds(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("confirm") != "yes" || len(r.PostForm["id"]) == 0 {
		http.Error(w, "请先确认要删除的失败订阅源", http.StatusBadRequest)
		return
	}
	ids := make([]int64, 0, len(r.PostForm["id"]))
	for _, raw := range r.PostForm["id"] {
		id := positiveID(raw)
		if id == 0 {
			http.Error(w, "订阅源无效", http.StatusBadRequest)
			return
		}
		ids = append(ids, id)
	}
	deleted, err := a.store.deleteFailedFeeds(r.Context(), ids)
	if err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/?notice=failed&deleted=%d", deleted), http.StatusSeeOther)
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
	if err := a.store.enqueue(r.Context(), filter.FeedID, filter.View == "pinned"); err != nil {
		webError(w, r, err)
		return
	}
	a.worker.notify()
	filter.Page, filter.Seed, filter.Batch = 1, 0, 0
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

func (a *webApp) feedHistory(w http.ResponseWriter, r *http.Request) {
	id := positiveID(r.PathValue("id"))
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "无法读取历史同步请求", http.StatusBadRequest)
			return
		}
		if err := a.store.enqueueHistory(r.Context(), id); err != nil {
			webError(w, r, err)
			return
		}
	}
	status, err := a.store.historyStatus(r.Context(), id)
	if err != nil {
		webError(w, r, err)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, status)
		return
	}
	select {
	case a.worker.historyWake <- struct{}{}:
	default:
	}
	filter := readFilter(r.PostForm)
	filter.FeedID = id
	http.Redirect(w, r, readerURL(filter, positiveID(r.PostForm.Get("article"))), http.StatusSeeOther)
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
	if field == "read" && value == "0" {
		id = 0
	}
	http.Redirect(w, r, readerURL(readFilter(r.PostForm), id), http.StatusSeeOther)
}

func (a *webApp) readPage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "无法读取本页文章", http.StatusBadRequest)
		return
	}
	values := r.PostForm["id"]
	if len(values) == 0 || len(values) > pageSize {
		http.Error(w, "本页文章数量无效", http.StatusBadRequest)
		return
	}
	ids := make([]any, 0, len(values))
	for _, value := range values {
		id := positiveID(value)
		if id == 0 {
			http.Error(w, "文章编号无效", http.StatusBadRequest)
			return
		}
		ids = append(ids, id)
	}
	if err := a.store.markPageRead(r.Context(), ids); err != nil {
		webError(w, r, err)
		return
	}
	http.Redirect(w, r, readerURL(readFilter(r.PostForm), positiveID(r.PostForm.Get("article"))), http.StatusSeeOther)
}

func (a *webApp) translateArticle(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, message string) {
		writeJSON(w, status, map[string]string{"error": message})
	}
	id := positiveID(r.PathValue("id"))
	if id == 0 {
		fail(http.StatusNotFound, "文章不存在")
		return
	}
	detail, err := a.store.article(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		fail(http.StatusNotFound, "文章不存在")
		return
	}
	if err != nil {
		slog.Error("读取待翻译文章失败", "article_id", id, "error", err)
		fail(http.StatusInternalServerError, "暂时无法读取文章")
		return
	}
	if detail.Translated {
		cached, err := a.store.translation(r.Context(), id)
		if err != nil {
			slog.Warn("读取文章译文失败", "article_id", id, "error", err)
			fail(http.StatusInternalServerError, "暂时无法读取译文")
			return
		}
		writeJSON(w, http.StatusOK, cached)
		return
	}
	if !a.translator.available() {
		fail(http.StatusServiceUnavailable, "未找到 QoderCN CLI，请安装并登录 qodercn 后重启 Mint RSS")
		return
	}
	text := translationText(detail)
	if !foreignArticle(detail.Title, text) {
		fail(http.StatusUnprocessableEntity, "这篇文章看起来已经是中文，无需翻译")
		return
	}
	settings, err := a.store.translationSettings(r.Context())
	if err != nil {
		slog.Warn("读取翻译模型设置失败", "article_id", id, "error", err)
		fail(http.StatusInternalServerError, "暂时无法读取翻译模型设置")
		return
	}
	source, ends := translationSource(text)
	job := translationJob{State: "pending"}
	a.translateMu.Lock()
	for articleID, old := range a.translationJobs {
		if !old.finished.IsZero() && time.Since(old.finished) > 15*time.Minute {
			delete(a.translationJobs, articleID)
		}
	}
	if current := a.translationJobs[id]; current.State == "pending" || current.State == "done" {
		a.translateMu.Unlock()
		writeJSON(w, http.StatusAccepted, current)
		return
	}
	a.translationJobs[id] = job
	a.translateMu.Unlock()
	signedIn, _ := r.Context().Value(browserSession{}).(bool)
	go a.runTranslation(context.WithoutCancel(r.Context()), detail, source, ends, settings, signedIn)
	writeJSON(w, http.StatusAccepted, job)
}

func (a *webApp) runTranslation(parent context.Context, detail entry, source string, ends []int, settings translationSettings, signedIn bool) {
	ctx, cancel := context.WithTimeout(parent, translateTimeout)
	translation, err := a.translator.translate(ctx, detail.Title, source, settings)
	cancel()
	job := translationJob{State: "failed"}
	switch {
	case errors.Is(err, errQoderLoginRequired):
		job.Error = "Qoder CN 尚未登录，请在运行 Mint RSS 的环境中执行 qodercn login 后重试"
		if signedIn {
			if loginURL, loginErr := a.translator.loginURL(parent); loginErr == nil {
				job.Error = "请用现有 Qoder CN 账号授权，完成后再次点击翻译。"
				job.LoginURL = loginURL
			} else {
				slog.Warn("获取 Qoder CN 授权链接失败", "error", loginErr)
			}
		}
	case err != nil:
		slog.Warn("翻译文章失败", "article_id", detail.ID, "error", err)
		job.Error = err.Error()
	default:
		ctx, cancel := context.WithTimeout(parent, 10*time.Second)
		err := a.store.saveTranslation(ctx, detail, translation, source, ends)
		cancel()
		switch {
		case errors.Is(err, sql.ErrNoRows):
			job.Error = "翻译期间文章已更新或删除，请刷新后重试"
		case err != nil:
			slog.Error("保存文章译文失败", "article_id", detail.ID, "error", err)
			job.Error = "译文已生成但保存失败，请稍后重试"
		default:
			job.State = "done"
		}
	}
	job.finished = time.Now()
	a.translateMu.Lock()
	a.translationJobs[detail.ID] = job
	a.translateMu.Unlock()
}

func (a *webApp) translationStatus(w http.ResponseWriter, r *http.Request) {
	id := positiveID(r.PathValue("id"))
	a.translateMu.Lock()
	job := a.translationJobs[id]
	a.translateMu.Unlock()
	if job.State == "" || !job.finished.IsZero() && time.Since(job.finished) > 15*time.Minute {
		var translated bool
		if err := a.store.db.QueryRowContext(r.Context(), `SELECT original_json IS NOT NULL FROM articles WHERE id=?`, id).Scan(&translated); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusNotFound, translationJob{State: "failed", Error: "文章不存在"})
			} else {
				writeJSON(w, http.StatusInternalServerError, translationJob{Error: "暂时无法读取翻译状态"})
			}
			return
		}
		job = translationJob{State: "idle"}
		if translated {
			job.State = "done"
		}
	}
	if signedIn, _ := r.Context().Value(browserSession{}).(bool); !signedIn {
		job.LoginURL = ""
	}
	writeJSON(w, http.StatusOK, job)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("JSON 响应中断", "error", err)
	}
}

func (a *webApp) status(w http.ResponseWriter, r *http.Request) {
	pending, checked, hasArticles, err := a.store.status(r.Context())
	if err != nil {
		webError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err = json.NewEncoder(w).Encode(struct {
		Pending     int  `json:"pending"`
		Checked     int  `json:"checked"`
		HasArticles bool `json:"has_articles"`
	}{pending, checked, hasArticles}); err != nil {
		slog.Debug("刷新状态响应中断", "error", err)
	}
}

func (a *webApp) render(w http.ResponseWriter, r *http.Request, data page, status int) {
	data.CanLogout, _ = r.Context().Value(browserSession{}).(bool)
	data.CSRF = a.csrfToken(w, r)
	data.BuildVersion = a.version
	data.BuildTime = a.builtAt
	message := r.URL.Query().Get("notice")
	data.OpenSidebar = message == "pinned" || message == "unpinned"
	a.translateMu.Lock()
	for id, job := range a.translationJobs {
		if job.State == "pending" {
			data.Translating = append(data.Translating, id)
		}
	}
	a.translateMu.Unlock()
	a.renderTemplate(w, r, "page", data, status)
}

func (a *webApp) renderTemplate(w http.ResponseWriter, r *http.Request, view string, data any, status int) {
	var output bytes.Buffer
	if err := a.views.ExecuteTemplate(&output, view, data); err != nil {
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
	filter := articleFilter{FeedID: positiveID(params.Get("feed")), Query: trimRunes(params.Get("q"), 120), Page: 1, Seed: positiveID(params.Get("sample"))}
	switch params.Get("view") {
	case "unread", "starred", "read", "pinned":
		filter.View = params.Get("view")
	case "archive":
		if filter.FeedID > 0 {
			filter.View = "archive"
		}
	case "recent":
		filter.View = "read"
	}
	if n, err := strconv.Atoi(params.Get("page")); err == nil && n > 0 {
		filter.Page = n
	}
	if filter.Seed > 0 && filter.FeedID == 0 && filter.View == "" && filter.Query == "" {
		if n, err := strconv.ParseUint(params.Get("batch"), 10, 32); err == nil {
			filter.Batch = uint32(n)
		}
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
	if filter.Seed > 0 {
		params.Set("sample", strconv.FormatInt(filter.Seed, 10))
	}
	if filter.Batch > 0 {
		params.Set("batch", strconv.FormatUint(uint64(filter.Batch), 10))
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
	case "pinned":
		return "订阅已置顶。"
	case "unpinned":
		return "已取消置顶。"
	case "pinned-collection":
		return "已生成置顶合集。"
	case "pin-required":
		return "请先置顶至少一个订阅源。"
	case "model-saved":
		return "已保存翻译模型设置。"
	case "timeouts":
		return fmt.Sprintf("已删除 %d 个超时订阅源。", positiveID(params.Get("deleted")))
	case "failed":
		return fmt.Sprintf("已删除 %d 个抓取失败的订阅源。", positiveID(params.Get("deleted")))
	default:
		return ""
	}
}

// cleanNext 只接受站内相对路径，避免开放重定向。
func cleanNext(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\r\n\\") {
		return ""
	}
	return raw
}

func withNotice(path, name string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + "notice=" + name
}
