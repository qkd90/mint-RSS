package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

const (
	translateTimeout  = 4 * time.Minute
	translateMaxRunes = 15000
)

// translatePrompt 只把正文交给模型，标题作为上下文参考。
const translatePrompt = `把用户提供的内容翻译成简体中文。内容开头是「标题：」和「正文：」，标题仅用于理解上下文。

要求：
1. 只翻译正文，不要输出标题。
2. 完整翻译，不省略、不总结、不加评论。
3. 保留原文段落结构，段落之间用空行分隔。
4. 只输出译文本身，不要输出任何说明、前缀或 Markdown 标记。`

type translator struct {
	cli   string
	model string
}

// newTranslator 探测可用的 QoderCN CLI，找不到时翻译按钮不显示。
func newTranslator() *translator {
	tr := &translator{model: os.Getenv("MINT_TRANSLATE_MODEL")}
	if path := strings.TrimSpace(os.Getenv("MINT_QODERCN_CLI")); path != "" {
		if _, err := os.Stat(path); err == nil {
			tr.cli = path
		}
		return tr
	}
	// Qoder CN 桌面版自带的独立 CLI 优先于 PATH 里的 npm 包装脚本。
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{"qoderclicn.exe", "qoderclicn"} {
			path := filepath.Join(home, ".qoder-cn", "bin", "qoderclicn", name)
			if _, err := os.Stat(path); err == nil {
				tr.cli = path
				return tr
			}
		}
	}
	for _, name := range []string{"qoderclicn", "qodercn"} {
		if path, err := exec.LookPath(name); err == nil {
			tr.cli = path
			return tr
		}
	}
	return tr
}

func (t *translator) available() bool { return t != nil && t.cli != "" }

// cliBlockedEnv 过滤 Qoder CN 桌面版注入给 Agent 进程的 SDK 运行变量，
// 否则独立 CLI 会误入 SDK 模式并静默退出。
var cliBlockedEnv = map[string]bool{
	"QODER_AGENT_SDK_ENTRYPOINT":           true,
	"QODER_AGENT_SDK_DAEMON":               true,
	"QODER_AGENT_SDK_VERSION":              true,
	"QODER_AGENT_SDK_WORKER_RUNTIME":       true,
	"QODERCLI_RUNTIME_PACKAGING":           true,
	"QODERCN_CLI":                          true,
	"QODERCN_SESSION_TYPE":                 true,
	"QODERCN_CLIENT_VERSION":               true,
	"QODERCN_CLI_MAX_SUBAGENT_SPAWN_DEPTH": true,
}

func cliEnv() []string {
	env := os.Environ()
	kept := env[:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !cliBlockedEnv[strings.ToUpper(name)] {
			kept = append(kept, entry)
		}
	}
	return kept
}

// command 组合 CLI 调用。Windows 的 npm 包装脚本需要通过 cmd.exe 解释。
func (t *translator) command(ctx context.Context, args []string) *exec.Cmd {
	switch strings.ToLower(filepath.Ext(t.cli)) {
	case ".cmd", ".bat":
		return exec.CommandContext(ctx, "cmd.exe", append([]string{"/c", t.cli}, args...)...)
	}
	return exec.CommandContext(ctx, t.cli, args...)
}

// translate 通过 QoderCN CLI 的非交互模式翻译一段文本。文章放在标准输入里，
// 避免长文本触及命令行参数长度上限。
func (t *translator) translate(ctx context.Context, title, text string) (string, error) {
	if !t.available() {
		return "", errors.New("未找到 QoderCN CLI，请安装并登录 qodercn 后重启 Mint RSS")
	}
	args := []string{"-p", translatePrompt, "--output-format", "json", "--tools", "", "--no-session-persistence"}
	if t.model != "" {
		args = append(args, "-m", t.model)
	}
	cmd := t.command(ctx, args)
	// 在临时目录执行，避免加载项目级的 AGENTS.md 等上下文。
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = cliSysProcAttr()
	cmd.Env = cliEnv()
	cmd.Stdin = strings.NewReader("标题：" + title + "\n\n正文：\n" + text)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("翻译超时，请稍后重试")
		}
		message := cleanCLIOutput(stderr.String())
		if message == "" {
			message = cleanCLIOutput(stdout.String())
		}
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("QoderCN CLI 调用失败：%s", message)
	}
	return parseCLIOutput(stdout.Bytes())
}

// parseCLIOutput 解析 `--output-format json` 的结果，兼容最后一行才是 JSON 的情况。
func parseCLIOutput(stdout []byte) (string, error) {
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return "", errors.New("QoderCN CLI 没有返回内容")
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var result struct {
			Result  string `json:"result"`
			IsError bool   `json:"is_error"`
		}
		if err := json.Unmarshal(line, &result); err != nil {
			continue
		}
		if result.IsError {
			message := cleanCLIOutput(result.Result)
			if message == "" {
				message = "QoderCN CLI 返回了错误"
			}
			return "", errors.New(message)
		}
		if text := strings.TrimSpace(result.Result); text != "" {
			return text, nil
		}
	}
	return "", fmt.Errorf("无法解析 QoderCN CLI 输出：%s", trimRunes(cleanCLIOutput(string(trimmed)), 120))
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func cleanCLIOutput(raw string) string {
	raw = ansiPattern.ReplaceAllString(raw, "")
	return trimRunes(strings.Join(strings.Fields(raw), " "), 200)
}

// plainTextHTML 把正文 HTML 转成按空行分段的纯文本，供翻译使用。
func plainTextHTML(source string) string {
	var text strings.Builder
	tokens := html.NewTokenizer(strings.NewReader(source))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return joinParagraphs(text.String())
		case html.TextToken:
			text.Write(tokens.Text())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := tokens.TagName()
			switch string(name) {
			case "p", "div", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "pre", "section", "article", "table", "ul", "ol":
				text.WriteByte('\n')
			}
		}
	}
}

func joinParagraphs(raw string) string {
	lines := make([]string, 0, strings.Count(raw, "\n")+1)
	for _, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n\n")
}

// foreignArticle 用汉字（含日文假名）占比判断文章是否需要翻译成中文。
func foreignArticle(title, content string) bool {
	text := plainTextHTML(content)
	if strings.TrimSpace(text) == "" {
		text = title
	}
	if runeLen(text) < 40 {
		return false
	}
	var cjk, letters int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			cjk++
		case unicode.IsLetter(r):
			letters++
		}
	}
	total := cjk + letters
	return total >= 40 && cjk*4 < total
}

func runeLen(value string) int {
	count := 0
	for range value {
		count++
	}
	return count
}
