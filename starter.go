package main

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
)

//go:embed seed/tidings-top200.opml
var tidingsOPML []byte

const (
	zhihuHotURL       = "https://www.zhihu.com/hot"
	legacyZhihuHotURL = "https://rsshub.rssforever.com/zhihu/hot"
	zhihuHotDataURL   = "https://api.zhihu.com/topstory/hot-lists/total?limit=30&reverse_order=0"
	hupuHomeURL       = "https://m.hupu.com/"
	hupuHomeTitle     = "虎扑首页"
	legacyHupuHotURL  = "https://m.hupu.com/hot"
)

func (s *store) seedFeeds(ctx context.Context, limit int) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// 换源时保留订阅主键，沿用原有条目、已读和收藏。
	if _, err := tx.ExecContext(ctx, `
UPDATE feeds SET url=?, next_fetch=0, revision=revision+1,
  validator_url='', etag='', last_modified=''
WHERE url=? AND NOT EXISTS (SELECT 1 FROM feeds WHERE url=?)`, zhihuHotURL, legacyZhihuHotURL, zhihuHotURL); err != nil {
		return 0, err
	}

	// 标记与订阅同事务提交，重启后也尊重用户删除或修改的结果。
	result, err := tx.ExecContext(ctx, `
INSERT INTO app_settings(key, value) VALUES ('starter_feeds_v1', 'imported')
ON CONFLICT(key) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	marked, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if marked == 0 {
		return 0, tx.Commit()
	}

	tidings, invalid, err := parseOPML(bytes.NewReader(tidingsOPML), limit)
	if err != nil {
		return 0, fmt.Errorf("读取预置的 Tidings OPML: %w", err)
	}
	if invalid != 0 {
		return 0, fmt.Errorf("预置的 Tidings OPML 包含 %d 个无效订阅", invalid)
	}
	hot := []feed{
		{URL: zhihuHotURL, Name: "知乎热榜", Group: "热榜", Limit: limit},
		{URL: hupuHomeURL, Name: hupuHomeTitle, Group: "热榜", Limit: limit},
	}
	added, err := insertFeeds(ctx, tx, append(hot, tidings...))
	if err != nil {
		return 0, err
	}
	return added, tx.Commit()
}
