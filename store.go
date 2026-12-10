package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
)

type store struct {
	db      *sql.DB
	csrfKey []byte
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
	Pending     bool
	Unread      int
	Total       int
	PinPosition int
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

	ZhihuAnswersCheckedAt int64
}

type articleFilter struct {
	View   string
	FeedID int64
	Query  string
	Page   int
	Seed   int64
	Batch  uint32
}

const (
	pageSize        = 40
	articlesPerFeed = 5
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("mint_shuffle", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		var key [16]byte
		binary.LittleEndian.PutUint64(key[:8], uint64(args[0].(int64)))
		binary.LittleEndian.PutUint64(key[8:], uint64(args[1].(int64)))
		sum := sha256.Sum256(key[:])
		return int64(binary.LittleEndian.Uint64(sum[:8])), nil
	})
}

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
	if err = db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key='csrf_key'").Scan(&s.csrfKey); err != nil {
		db.Close()
		return nil, fmt.Errorf("读取表单签名密钥: %w", err)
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
	if version > 4 {
		return fmt.Errorf("数据库版本 %d 高于当前程序所支持的版本", version)
	}
	if version == 0 {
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
CREATE INDEX articles_starred ON articles(sort_date DESC, id DESC) WHERE is_starred = 1;`)
		if err != nil {
			return err
		}
	}
	if version < 2 {
		_, err = tx.ExecContext(ctx, `
CREATE TABLE app_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE login_sessions (
	token_hash BLOB PRIMARY KEY NOT NULL,
	expires_at INTEGER NOT NULL,
	remembered INTEGER NOT NULL CHECK(remembered IN (0, 1))
);
CREATE INDEX login_sessions_expiry ON login_sessions(expires_at);
PRAGMA user_version = 2;`)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO app_settings(key, value) VALUES ('csrf_key', ?)", rand.Text()); err != nil {
			return err
		}
	}
	if version < 3 {
		// 迁移前的排序规则即订阅展示顺序，用 position 固化，之后允许手动调整。
		_, err = tx.ExecContext(ctx, `
ALTER TABLE feeds ADD COLUMN position INTEGER NOT NULL DEFAULT 0;
UPDATE feeds SET position = (
	SELECT ranked.rn FROM (
		SELECT id, row_number() OVER (
			PARTITION BY group_name
			ORDER BY coalesce(nullif(name,''),nullif(title,''),url) COLLATE NOCASE, id
		) - 1 AS rn FROM feeds
	) ranked WHERE ranked.id=feeds.id
);
PRAGMA user_version = 3;`)
		if err != nil {
			return err
		}
	}
	if version < 4 {
		_, err = tx.ExecContext(ctx, `
ALTER TABLE articles ADD COLUMN zhihu_hot_rank INTEGER NOT NULL DEFAULT 0;
ALTER TABLE articles ADD COLUMN zhihu_answers_checked_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX articles_zhihu_hot ON articles(feed_id, zhihu_hot_rank) WHERE zhihu_hot_rank>0;
PRAGMA user_version = 4;`)
		if err != nil {
			return err
		}
	}
	// 独立的置顶表允许旧镜像继续读取原有订阅和文章，支持回退。
	if _, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS feed_pins (
	feed_id INTEGER PRIMARY KEY REFERENCES feeds(id) ON DELETE CASCADE,
	position INTEGER NOT NULL CHECK(position > 0)
);
CREATE TABLE IF NOT EXISTS article_views (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	viewed_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS article_views_latest ON article_views(viewed_at DESC, article_id DESC);
CREATE TABLE IF NOT EXISTS translations (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	content TEXT NOT NULL,
	created_at INTEGER NOT NULL
);`); err != nil {
		return err
	}
	// 换源时沿用订阅 ID，让原有文章、收藏和设置继续可用。
	if _, err = tx.ExecContext(ctx, `
UPDATE feeds SET url=?, name=CASE WHEN name='虎扑热榜' THEN ? ELSE name END,
	next_fetch=0, revision=revision+1, validator_url='', etag='', last_modified=''
WHERE url=? AND NOT EXISTS (SELECT 1 FROM feeds WHERE url=?)`, hupuHomeURL, hupuHomeTitle, legacyHupuHotURL, hupuHomeURL); err != nil {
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
	added, err := insertFeeds(ctx, tx, feeds)
	if err != nil {
		return 0, err
	}
	return added, tx.Commit()
}

func insertFeeds(ctx context.Context, tx *sql.Tx, feeds []feed) (int, error) {
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO feeds(url, name, group_name, fetch_limit, position)
VALUES (?, ?, ?, ?, (SELECT coalesce(max(position)+1, 0) FROM feeds WHERE group_name=?))
ON CONFLICT(url) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	var added int
	for _, f := range feeds {
		result, err := stmt.ExecContext(ctx, f.URL, f.Name, f.Group, f.Limit, f.Group)
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		added += int(n)
	}
	return added, nil
}

func (s *store) saveSession(ctx context.Context, key, oldKey []byte, now, expires int64, remembered bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM login_sessions WHERE expires_at<=? OR token_hash=?", now, oldKey); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO login_sessions(token_hash, expires_at, remembered) VALUES (?, ?, ?)", key, expires, remembered); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) session(ctx context.Context, key []byte, now int64) (expires int64, remembered bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT expires_at, remembered FROM login_sessions WHERE token_hash=? AND expires_at>?", key, now).
		Scan(&expires, &remembered)
	return
}

func (s *store) extendSession(ctx context.Context, key []byte, now, expiry int64) error {
	return changed(s.db.ExecContext(ctx, "UPDATE login_sessions SET expires_at=max(expires_at, ?) WHERE token_hash=? AND expires_at>? AND remembered=1", expiry, key, now))
}

func (s *store) deleteSession(ctx context.Context, key []byte) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM login_sessions WHERE token_hash=?", key)
	return err
}

const hupuFeedURLsSQL = "'" + hupuHomeURL + "', '" + legacyHupuHotURL + "'"

const feedColumns = `f.id, f.url, f.name, f.title, f.group_name, f.fetch_limit, f.last_checked, f.last_success, f.last_error, (f.next_fetch=0),
	(SELECT count(*) FROM articles WHERE feed_id=f.id AND is_read=0 AND (url<>'' OR f.url NOT IN (` + hupuFeedURLsSQL + `))),
	(SELECT count(*) FROM articles WHERE feed_id=f.id),
	coalesce((SELECT position FROM feed_pins WHERE feed_id=f.id), 0)`

const feedOrder = `f.group_name COLLATE NOCASE, f.position, coalesce(nullif(f.name,''),nullif(f.title,''),f.url) COLLATE NOCASE, f.id`

func scanFeeds(rows *sql.Rows) ([]feed, error) {
	var result []feed
	for rows.Next() {
		var f feed
		if err := rows.Scan(&f.ID, &f.URL, &f.Name, &f.Title, &f.Group, &f.Limit, &f.LastChecked,
			&f.LastSuccess, &f.LastError, &f.Pending, &f.Unread, &f.Total, &f.PinPosition); err != nil {
			return nil, err
		}
		result = append(result, f)
	}
	return result, rows.Err()
}

func (s *store) feeds(ctx context.Context) ([]feed, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+feedColumns+" FROM feeds f ORDER BY "+feedOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFeeds(rows)
}

// timedOutFeeds 返回最近一次抓取超时的订阅。
func (s *store) timedOutFeeds(ctx context.Context) ([]feed, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+feedColumns+" FROM feeds f WHERE instr(f.last_error, '超时')>0 ORDER BY "+feedOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFeeds(rows)
}

func (s *store) deleteTimeoutFeeds(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM feeds WHERE instr(last_error, '超时')>0")
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

func (s *store) deleteFailedFeeds(ctx context.Context, ids []int64) (int, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM feeds WHERE last_error<>'' AND id IN (SELECT value FROM json_each(?))", string(list))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

func (s *store) setFeedPinned(ctx context.Context, id int64, pinned bool) error {
	if !pinned {
		_, err := s.db.ExecContext(ctx, "DELETE FROM feed_pins WHERE feed_id=?", id)
		return err
	}
	return changed(s.db.ExecContext(ctx, `
INSERT INTO feed_pins(feed_id, position)
SELECT id, (SELECT coalesce(max(position),0)+1 FROM feed_pins) FROM feeds WHERE id=?
ON CONFLICT(feed_id) DO UPDATE SET position=feed_pins.position`, id))
}

func (s *store) createPinnedCollection(ctx context.Context) error {
	return changed(s.db.ExecContext(ctx, `
INSERT INTO app_settings(key, value)
SELECT 'pinned_collection', 'enabled' WHERE EXISTS (SELECT 1 FROM feed_pins)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`))
}

// moveFeed 在置顶区或当前分组的可见订阅之间移动，保留置顶源在原分组的位置。
func (s *store) moveFeed(ctx context.Context, id int64, direction string) error {
	if direction != "up" && direction != "down" {
		return errors.New("未知的排序方向")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var group string
	var pinned bool
	if err = tx.QueryRowContext(ctx, `
SELECT group_name, EXISTS (SELECT 1 FROM feed_pins WHERE feed_id=f.id) FROM feeds f WHERE id=?`, id).
		Scan(&group, &pinned); err != nil {
		return err
	}
	query := `SELECT f.id, EXISTS (SELECT 1 FROM feed_pins WHERE feed_id=f.id) FROM feeds f WHERE group_name=?
ORDER BY position, coalesce(nullif(name,''),nullif(title,''),url) COLLATE NOCASE, id`
	args := []any{group}
	update := "UPDATE feeds SET position=? WHERE id=?"
	if pinned {
		query, args = "SELECT feed_id, 0 FROM feed_pins ORDER BY position DESC, feed_id", nil
		update = "UPDATE feed_pins SET position=? WHERE feed_id=?"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var ids []int64
	var visible []int
	index := -1
	for rows.Next() {
		var feedID int64
		var hidden bool
		if err = rows.Scan(&feedID, &hidden); err != nil {
			rows.Close()
			return err
		}
		if !hidden {
			if feedID == id {
				index = len(visible)
			}
			visible = append(visible, len(ids))
		}
		ids = append(ids, feedID)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	target := index - 1
	if direction == "down" {
		target = index + 1
	}
	if index < 0 || target < 0 || target >= len(visible) {
		return tx.Commit()
	}
	index, target = visible[index], visible[target]
	ids[index], ids[target] = ids[target], ids[index]
	stmt, err := tx.PrepareContext(ctx, update)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for position, feedID := range ids {
		if pinned {
			position = len(ids) - position
		}
		if _, err = stmt.ExecContext(ctx, position, feedID); err != nil {
			return err
		}
	}
	return tx.Commit()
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

func (s *store) enqueue(ctx context.Context, id int64, pinnedOnly bool) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE feeds SET next_fetch=0, revision=revision+1 WHERE next_fetch<>0 AND (?=0 OR id=?)
AND (NOT ? OR id IN (SELECT feed_id FROM feed_pins))`, id, id, pinnedOnly)
	return err
}

func (s *store) due(ctx context.Context, limit int) ([]fetchTarget, error) {
	// 只有明确排队的订阅需要抓取。旧版本写入的计划时间表示未排队。
	rows, err := s.db.QueryContext(ctx, `
SELECT id, url, fetch_limit, revision, validator_url, etag, last_modified
FROM feeds WHERE next_fetch=0 ORDER BY id LIMIT ?`, limit)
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

func (s *store) saveFetch(ctx context.Context, target fetchTarget, result fetchResult, now int64) error {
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
WHERE id=? AND revision=?`, now, now, result.Error, result.Error, now, result.Title,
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
		zhihuHot := isZhihuHot(target.URL)
		if zhihuHot {
			// 只有成功抓到热榜时才更新当前排行，旧文章仍保留在归档中。
			if _, err := tx.ExecContext(ctx, "UPDATE articles SET zhihu_hot_rank=0 WHERE feed_id=? AND zhihu_hot_rank>0", target.ID); err != nil {
				return err
			}
		}
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO articles(feed_id, entry_key, title, url, author, summary, content, image, published_at, sort_date, zhihu_hot_rank, zhihu_answers_checked_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(feed_id, entry_key) DO UPDATE SET
	title=excluded.title, url=excluded.url, author=excluded.author, summary=excluded.summary,
	content=excluded.content, image=excluded.image,
	published_at=coalesce(nullif(excluded.published_at,0), articles.published_at),
	sort_date=coalesce(nullif(excluded.published_at,0), articles.sort_date),
	zhihu_hot_rank=excluded.zhihu_hot_rank, zhihu_answers_checked_at=excluded.zhihu_answers_checked_at
WHERE (articles.title,articles.url,articles.author,articles.summary,articles.content,articles.image,articles.published_at,
	articles.zhihu_hot_rank,articles.zhihu_answers_checked_at)
	IS NOT (excluded.title,excluded.url,excluded.author,excluded.summary,excluded.content,excluded.image,
		coalesce(nullif(excluded.published_at,0),articles.published_at),excluded.zhihu_hot_rank,excluded.zhihu_answers_checked_at)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := len(result.Entries) - 1; i >= 0; i-- {
			a := result.Entries[i]
			hotRank := 0
			if zhihuHot {
				hotRank = i + 1
			}
			sortDate := a.Date
			if sortDate == 0 {
				sortDate = now
			}
			if _, err = stmt.ExecContext(ctx, target.ID, a.Key, a.Title, a.URL, a.Author, a.Summary,
				a.Content, a.Image, a.Date, sortDate, hotRank, a.ZhihuAnswersCheckedAt); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

const entryColumns = `a.id, a.feed_id, coalesce(nullif(f.name,''),nullif(f.title,''),f.url),
	a.title, a.url, a.author, a.summary, a.image, a.published_at, a.sort_date, a.is_read, a.is_starred`

func (s *store) articles(ctx context.Context, filter articleFilter) ([]entry, int, int, error) {
	recent := filter.View == "recent"
	where := " WHERE 1=1"
	args := make([]any, 0, 4)
	if filter.FeedID > 0 {
		where += " AND a.feed_id=?"
		args = append(args, filter.FeedID)
	}
	switch filter.View {
	case "unread":
		where += " AND a.is_read=0"
	case "starred":
		where += " AND a.is_starred=1"
	case "pinned":
		where += " AND a.feed_id IN (SELECT feed_id FROM feed_pins)"
	}
	if filter.Query != "" {
		where += " AND (instr(lower(a.title),lower(?))>0 OR instr(lower(a.summary),lower(?))>0)"
		args = append(args, filter.Query, filter.Query)
	} else if filter.View != "starred" && !recent {
		// 旧虎扑榜单没有原帖链接，仍可通过搜索、收藏和最近浏览访问。
		where += ` AND (a.zhihu_hot_rank>0 OR NOT EXISTS (
SELECT 1 FROM articles hot WHERE hot.feed_id=a.feed_id AND hot.zhihu_hot_rank>0))
AND (a.url<>'' OR NOT EXISTS (SELECT 1 FROM feeds source WHERE source.id=a.feed_id AND source.url IN (` + hupuFeedURLsSQL + `)))`
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, 0, err
	}
	defer tx.Rollback()
	countQuery := `SELECT coalesce(sum(min(article_count, ?)), 0) FROM (
SELECT count(*) AS article_count FROM articles a` + where + ` GROUP BY a.feed_id)`
	countArgs := append([]any{articlesPerFeed}, args...)
	const historySource = ` FROM article_views v JOIN articles a ON a.id=v.article_id`
	if recent {
		countQuery, countArgs = `SELECT count(*)`+historySource+where, args
	}
	var total int
	if err = tx.QueryRowContext(ctx, countQuery, countArgs...).Scan(&total); err != nil {
		return nil, 0, 0, err
	}
	page := min(max(1, filter.Page), max(1, (total+pageSize-1)/pageSize))
	var rows *sql.Rows
	if recent {
		rows, err = tx.QueryContext(ctx, `SELECT `+entryColumns+historySource+` JOIN feeds f ON f.id=a.feed_id`+where+
			` ORDER BY v.viewed_at DESC, v.article_id DESC LIMIT ? OFFSET ?`, append(args, pageSize, (page-1)*pageSize)...)
	} else {
		// 每个源沿固定的随机顺序取下一段，末尾不足五篇时从头补齐，再打散各源的结果。
		batchOffset := int64(filter.Batch) * articlesPerFeed
		orderSeed := ^filter.Seed ^ int64(filter.Batch)
		queryArgs := append([]any{filter.Seed}, args...)
		queryArgs = append(queryArgs, batchOffset, articlesPerFeed, orderSeed, pageSize, (page-1)*pageSize)
		rows, err = tx.QueryContext(ctx, `WITH ranked AS (
SELECT a.id, row_number() OVER (PARTITION BY a.feed_id ORDER BY mint_shuffle(a.id, ?), a.id) AS source_rank,
count(*) OVER (PARTITION BY a.feed_id) AS source_total
FROM articles a`+where+`)
SELECT `+entryColumns+` FROM ranked JOIN articles a ON a.id=ranked.id JOIN feeds f ON f.id=a.feed_id
WHERE (ranked.source_rank - 1 + ranked.source_total - (? % ranked.source_total)) % ranked.source_total < ?
ORDER BY mint_shuffle(a.id, ?), a.id LIMIT ? OFFSET ?`, queryArgs...)
	}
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

func (s *store) recordArticleView(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO article_views(article_id, viewed_at) VALUES (?, ?)
ON CONFLICT(article_id) DO UPDATE SET viewed_at=max(article_views.viewed_at, excluded.viewed_at)`, id, time.Now().UnixMicro())
	return err
}

func (s *store) translation(ctx context.Context, id int64) (string, error) {
	var content string
	err := s.db.QueryRowContext(ctx, "SELECT content FROM translations WHERE article_id=?", id).Scan(&content)
	return content, err
}

func (s *store) saveTranslation(ctx context.Context, id int64, content string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO translations(article_id, content, created_at) VALUES (?, ?, ?)
ON CONFLICT(article_id) DO UPDATE SET content=excluded.content, created_at=excluded.created_at`,
		id, content, time.Now().Unix())
	return err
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

func (s *store) status(ctx context.Context) (pending, checked int, hasArticles bool, err error) {
	err = s.db.QueryRowContext(ctx, `
SELECT count(CASE WHEN next_fetch=0 THEN 1 END), coalesce(max(last_checked),0),
	EXISTS(SELECT 1 FROM articles) FROM feeds`).
		Scan(&pending, &checked, &hasArticles)
	return
}
