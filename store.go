package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type store struct {
	db *sql.DB
}

type feed struct {
	ID          int64
	URL         string
	Name        string
	Title       string
	Group       string
	Limit       int
	LastChecked int64
	LastSuccess int64
	LastError   string
	NextFetch   int64
	Unread      int
	Total       int
}

func (f feed) Label() string {
	for _, label := range []string{f.Name, f.Title, f.URL} {
		if label != "" {
			return label
		}
	}
	return ""
}

type fetchTarget struct {
	ID           int64
	URL          string
	Limit        int
	Revision     int64
	ValidatorURL string
	ETag         string
	LastModified string
}

type fetchResult struct {
	Title        string
	ValidatorURL string
	ETag         string
	LastModified string
	Unchanged    bool
	Error        string
	RetryAt      time.Time
	Entries      []entry
}

type entry struct {
	ID       int64
	FeedID   int64
	FeedName string
	Key      string
	Title    string
	URL      string
	Author   string
	Summary  string
	Content  string
	Image    string
	Date     int64
	SortDate int64
	Read     bool
	Starred  bool
}

type articleFilter struct {
	View   string
	FeedID int64
	Query  string
	Page   int
}

const pageSize = 40

func openStore(ctx context.Context, path string) (*store, error) {
	fullPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(fullPath), 0750); err != nil {
		return nil, fmt.Errorf("创建 SQLite 数据目录: %w", err)
	}
	fileURL := url.URL{
		Scheme:   "file",
		Path:     "/" + strings.TrimPrefix(filepath.ToSlash(fullPath), "/"),
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)",
	}
	db, err := sql.Open("sqlite", fileURL.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db}
	if err = s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化 SQLite: %w", err)
	}
	return s, nil
}

func (s *store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		_, err = tx.ExecContext(ctx, `
CREATE TABLE feeds (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	url TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	group_name TEXT NOT NULL DEFAULT '',
	fetch_limit INTEGER NOT NULL CHECK(fetch_limit BETWEEN 1 AND 1000),
	etag TEXT NOT NULL DEFAULT '',
	last_modified TEXT NOT NULL DEFAULT '',
	validator_url TEXT NOT NULL DEFAULT '',
	last_checked INTEGER NOT NULL DEFAULT 0,
	last_success INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	next_fetch INTEGER NOT NULL DEFAULT 0,
	revision INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX feeds_due ON feeds(next_fetch, id);

CREATE TABLE articles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	feed_id INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
	entry_key TEXT NOT NULL,
	title TEXT NOT NULL,
	url TEXT NOT NULL,
	author TEXT NOT NULL,
	summary TEXT NOT NULL,
	content TEXT NOT NULL,
	image TEXT NOT NULL,
	published_at INTEGER NOT NULL,
	sort_date INTEGER NOT NULL,
	is_read INTEGER NOT NULL DEFAULT 0,
	is_starred INTEGER NOT NULL DEFAULT 0,
	UNIQUE(feed_id, entry_key)
);
CREATE INDEX articles_timeline ON articles(sort_date DESC, id DESC);
CREATE INDEX articles_feed ON articles(feed_id, sort_date DESC, id DESC);
CREATE INDEX articles_unread ON articles(feed_id) WHERE is_read = 0;
CREATE INDEX articles_unread_timeline ON articles(sort_date DESC, id DESC) WHERE is_read = 0;
CREATE INDEX articles_starred ON articles(sort_date DESC, id DESC) WHERE is_starred = 1;
PRAGMA user_version = 1;`)
	case 1:
	default:
		return fmt.Errorf("数据库版本 %d 高于当前程序所支持的版本", version)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) addFeeds(ctx context.Context, feeds []feed) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO feeds(url, name, group_name, fetch_limit) VALUES (?, ?, ?, ?)
ON CONFLICT(url) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	var added int
	for _, f := range feeds {
		result, err := stmt.ExecContext(ctx, f.URL, f.Name, f.Group, f.Limit)
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		added += int(n)
	}
	return added, tx.Commit()
}

func (s *store) feeds(ctx context.Context) ([]feed, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT f.id, f.url, f.name, f.title, f.group_name, f.fetch_limit, f.last_checked, f.last_success, f.last_error, f.next_fetch,
	(SELECT count(*) FROM articles WHERE feed_id=f.id AND is_read=0),
	(SELECT count(*) FROM articles WHERE feed_id=f.id)
FROM feeds f
ORDER BY f.group_name COLLATE NOCASE, coalesce(nullif(f.name,''),nullif(f.title,''),f.url) COLLATE NOCASE, f.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []feed
	for rows.Next() {
		var f feed
		if err := rows.Scan(&f.ID, &f.URL, &f.Name, &f.Title, &f.Group, &f.Limit, &f.LastChecked,
			&f.LastSuccess, &f.LastError, &f.NextFetch, &f.Unread, &f.Total); err != nil {
			return nil, err
		}
		result = append(result, f)
	}
	return result, rows.Err()
}

func (s *store) updateFeed(ctx context.Context, f feed) error {
	// 上限变动后重新读取原始订阅，避免上游的 304 跳过新配置。
	return changed(s.db.ExecContext(ctx, `
UPDATE feeds SET name=?, group_name=?, fetch_limit=?,
	next_fetch=CASE WHEN fetch_limit<>? THEN 0 ELSE next_fetch END,
	revision=revision+(fetch_limit<>?),
	etag=CASE WHEN fetch_limit<>? THEN '' ELSE etag END,
	last_modified=CASE WHEN fetch_limit<>? THEN '' ELSE last_modified END,
	validator_url=CASE WHEN fetch_limit<>? THEN '' ELSE validator_url END
WHERE id=?`, f.Name, f.Group, f.Limit, f.Limit, f.Limit, f.Limit, f.Limit, f.Limit, f.ID))
}

func (s *store) deleteFeed(ctx context.Context, id int64) error {
	return changed(s.db.ExecContext(ctx, "DELETE FROM feeds WHERE id=?", id))
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *store) enqueue(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE feeds SET next_fetch=0, revision=revision+1 WHERE next_fetch<>0 AND (?=0 OR id=?)`, id, id)
	return err
}

func (s *store) due(ctx context.Context, now int64, limit int) ([]fetchTarget, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, url, fetch_limit, revision, validator_url, etag, last_modified
FROM feeds WHERE next_fetch<=? ORDER BY next_fetch, id LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []fetchTarget
	for rows.Next() {
		var f fetchTarget
		if err := rows.Scan(&f.ID, &f.URL, &f.Limit, &f.Revision, &f.ValidatorURL, &f.ETag, &f.LastModified); err != nil {
			return nil, err
		}
		targets = append(targets, f)
	}
	return targets, rows.Err()
}

func (s *store) saveFetch(ctx context.Context, target fetchTarget, result fetchResult, now, next int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 订阅设置、手动排队或删除可能发生在网络请求期间。
	err = changed(tx.ExecContext(ctx, `
UPDATE feeds SET last_checked=?, next_fetch=?, last_error=?,
	last_success=CASE WHEN ?='' THEN ? ELSE last_success END,
	title=coalesce(nullif(?, ''), title),
	validator_url=CASE WHEN ? THEN ? ELSE validator_url END,
	etag=CASE WHEN ? THEN ? ELSE etag END,
	last_modified=CASE WHEN ? THEN ? ELSE last_modified END
WHERE id=? AND revision=?`, now, next, result.Error, result.Error, now, result.Title,
		result.Error == "" && !result.Unchanged, result.ValidatorURL,
		result.Error == "" && !result.Unchanged, result.ETag,
		result.Error == "" && !result.Unchanged, result.LastModified, target.ID, target.Revision))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(result.Entries) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO articles(feed_id, entry_key, title, url, author, summary, content, image, published_at, sort_date)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(feed_id, entry_key) DO UPDATE SET
	title=excluded.title, url=excluded.url, author=excluded.author, summary=excluded.summary,
	content=excluded.content, image=excluded.image,
	published_at=coalesce(nullif(excluded.published_at,0), articles.published_at),
	sort_date=coalesce(nullif(excluded.published_at,0), articles.sort_date)
WHERE (articles.title,articles.url,articles.author,articles.summary,articles.content,articles.image,articles.published_at)
	IS NOT (excluded.title,excluded.url,excluded.author,excluded.summary,excluded.content,excluded.image,
		coalesce(nullif(excluded.published_at,0),articles.published_at))`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := len(result.Entries) - 1; i >= 0; i-- {
			a := result.Entries[i]
			sortDate := a.Date
			if sortDate == 0 {
				sortDate = now
			}
			if _, err = stmt.ExecContext(ctx, target.ID, a.Key, a.Title, a.URL, a.Author, a.Summary,
				a.Content, a.Image, a.Date, sortDate); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

const entryColumns = `a.id, a.feed_id, coalesce(nullif(f.name,''),nullif(f.title,''),f.url),
	a.title, a.url, a.author, a.summary, a.image, a.published_at, a.sort_date, a.is_read, a.is_starred`

func (s *store) articles(ctx context.Context, filter articleFilter) ([]entry, int, int, error) {
	where := " WHERE 1=1"
	args := make([]any, 0, 5)
	if filter.FeedID > 0 {
		where += " AND a.feed_id=?"
		args = append(args, filter.FeedID)
	}
	switch filter.View {
	case "unread":
		where += " AND a.is_read=0"
	case "starred":
		where += " AND a.is_starred=1"
	}
	if filter.Query != "" {
		where += " AND (instr(lower(a.title),lower(?))>0 OR instr(lower(a.summary),lower(?))>0)"
		args = append(args, filter.Query, filter.Query)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, 0, err
	}
	defer tx.Rollback()
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM articles a"+where, args...).Scan(&total); err != nil {
		return nil, 0, 0, err
	}
	page := min(filter.Page, max(1, (total+pageSize-1)/pageSize))
	rows, err := tx.QueryContext(ctx, "SELECT "+entryColumns+" FROM articles a JOIN feeds f ON f.id=a.feed_id"+
		where+" ORDER BY a.sort_date DESC, a.id DESC LIMIT ? OFFSET ?", append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	var articles []entry
	for rows.Next() {
		var a entry
		if err = rows.Scan(&a.ID, &a.FeedID, &a.FeedName, &a.Title, &a.URL, &a.Author, &a.Summary, &a.Image,
			&a.Date, &a.SortDate, &a.Read, &a.Starred); err != nil {
			return nil, 0, 0, err
		}
		articles = append(articles, a)
	}
	if err = rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	return articles, total, page, tx.Commit()
}

func (s *store) article(ctx context.Context, id int64) (entry, error) {
	var a entry
	err := s.db.QueryRowContext(ctx, "SELECT "+entryColumns+
		", a.content FROM articles a JOIN feeds f ON f.id=a.feed_id WHERE a.id=?", id).
		Scan(&a.ID, &a.FeedID, &a.FeedName, &a.Title, &a.URL, &a.Author, &a.Summary, &a.Image,
			&a.Date, &a.SortDate, &a.Read, &a.Starred, &a.Content)
	return a, err
}

func (s *store) articleState(ctx context.Context, id int64, field string, value bool) error {
	switch field {
	case "read":
		return changed(s.db.ExecContext(ctx, "UPDATE articles SET is_read=? WHERE id=?", value, id))
	case "star":
		return changed(s.db.ExecContext(ctx, "UPDATE articles SET is_starred=? WHERE id=?", value, id))
	default:
		return errors.New("未知的文章状态")
	}
}

func (s *store) status(ctx context.Context, now int64) (pending, checked int, err error) {
	err = s.db.QueryRowContext(ctx, `
SELECT count(CASE WHEN next_fetch<=? THEN 1 END), coalesce(max(last_checked),0) FROM feeds`, now).
		Scan(&pending, &checked)
	return
}
