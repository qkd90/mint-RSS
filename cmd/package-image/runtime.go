package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// 与 Dockerfile 中固定的 Debian 镜像和 QoderCN CLI 版本对应。
	debianLayerHash = "40748add9f4f6f944f334cbfc286590d6e93f60fb06f6ee7ffa1b894080ad861"
	debianDiffID    = "sha256:54ae9782e24f4abba5eebc5cc388f983b590abb011b69f20e0e592240bb7a698"
	qoderURL        = "https://static.qoder.com.cn/qoder-cli-cn/releases/1.1.109/qoderclicn-linux-x64.tar.gz"
	qoderHash       = "95ccbc0268d54307cd4c1c5f2ab67da8f8819d61010a87814c814d69079e56cc"

	downloadAttempts = 12
	downloadStall    = 90 * time.Second
)

// Docker Hub 直连在国内网络经常被握手重置或传输中断，按顺序轮换官方仓库和
// 公共镜像源，下载结果最终由 SHA-256 校验，镜像源无法篡改内容。
var debianRegistries = []string{
	"https://registry-1.docker.io",
	"https://docker.m.daocloud.io",
	"https://docker.1ms.run",
}

type downloadSource struct {
	name string
	url  string
}

func newDownloadClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: &downloadTransport{transport}}
}

type downloadTransport struct {
	*http.Transport
}

// 镜像仓库会重定向到独立的下载域名。仅在代理提前断开时直连重试当前请求一次。
func (t *downloadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.Transport.RoundTrip(req)
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return response, err
	}
	if t.Proxy == nil || req.URL.Scheme != "https" || req.Method != http.MethodGet || req.Body != nil || req.Context().Err() != nil {
		return nil, err
	}
	proxy, proxyErr := t.Proxy(req)
	if proxyErr != nil || proxy == nil {
		return nil, err
	}

	fmt.Printf("通过代理访问 %s 时连接中断，改为直连重试\n", req.URL.Hostname())
	direct := t.Transport.Clone()
	direct.Proxy = nil
	direct.DisableKeepAlives = true
	return direct.RoundTrip(req.Clone(req.Context()))
}

func downloadRuntime(ctx context.Context) (base, qoder []byte, err error) {
	client := newDownloadClient()
	sources := make([]downloadSource, 0, len(debianRegistries))
	for _, registry := range debianRegistries {
		sources = append(sources, downloadSource{
			name: strings.TrimPrefix(registry, "https://"),
			url:  registry + "/v2/library/debian/blobs/sha256:" + debianLayerHash,
		})
	}
	fmt.Println("下载 Debian 运行时")
	base, err = downloadAsset(ctx, client, sources, debianLayerHash, 48<<20)
	if err != nil {
		return nil, nil, fmt.Errorf("下载 Debian 运行时: %w", err)
	}
	fmt.Println("下载 QoderCN CLI")
	qoder, err = downloadAsset(ctx, client, []downloadSource{{name: "static.qoder.com.cn", url: qoderURL}}, qoderHash, 128<<20)
	if err != nil {
		return nil, nil, fmt.Errorf("下载 QoderCN CLI: %w", err)
	}
	return base, qoder, nil
}

// downloadAsset 轮换下载源并重试，连接中断时按已接收字节断点续传，
// 直到 SHA-256 校验通过；镜像源要求 Bearer 授权时自动换取令牌。
func downloadAsset(ctx context.Context, client *http.Client, sources []downloadSource, hash string, maxSize int64) ([]byte, error) {
	tokens := make(map[string]string)
	var data []byte
	var lastErr error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		source := sources[(attempt-1)%len(sources)]
		if attempt > len(sources) {
			fmt.Printf("重试 %s（已下载 %d MB）\n", source.name, len(data)>>20)
		}
		received, err := fetchInto(ctx, client, source, tokens, &data, maxSize)
		if err != nil {
			lastErr = err
			continue
		}
		if !received {
			continue
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		if sum == hash {
			return data, nil
		}
		// 完整接收但校验不符说明该源内容异常，丢弃后换源重来。
		data = nil
		lastErr = fmt.Errorf("%s 返回的内容与预期 SHA-256 不符", source.name)
	}
	if lastErr == nil {
		lastErr = errors.New("下载被中断")
	}
	return nil, lastErr
}

// fetchInto 尝试从单个源继续下载，把续传后的进度写回 data。
// 返回 received=true 表示响应体被完整接收到末尾；传输中断时 error 非空但 data 保留已有进度。
func fetchInto(ctx context.Context, client *http.Client, source downloadSource, tokens map[string]string, data *[]byte, maxSize int64) (bool, error) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, source.url, nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-", len(*data)))
	if token := tokens[source.name]; token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source.name, err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusUnauthorized {
		token, err := fetchRegistryToken(attemptCtx, client, response.Header.Get("Www-Authenticate"))
		if err != nil {
			return false, fmt.Errorf("%s: %w", source.name, err)
		}
		tokens[source.name] = token
		return false, nil
	}
	switch response.StatusCode {
	case http.StatusOK:
		*data = (*data)[:0] // 服务器忽略了 Range，重新接收
	case http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		offset := len(*data)
		*data = nil
		return false, fmt.Errorf("%s 不支持从偏移 %d 续传", source.name, offset)
	default:
		return false, fmt.Errorf("%s 返回 HTTP %d", source.name, response.StatusCode)
	}

	// 传输停滞（无任何字节到达）超过 downloadStall 时中断本次尝试，保留已接收进度。
	watchdog := time.AfterFunc(downloadStall, cancel)
	defer watchdog.Stop()
	buffer := make([]byte, 64<<10)
	var readErr error
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			*data = append(*data, buffer[:n]...)
			watchdog.Reset(downloadStall)
		}
		if int64(len(*data)) > maxSize {
			*data = nil
			return false, fmt.Errorf("%s 返回内容超过 %d MB 上限", source.name, maxSize>>20)
		}
		if err != nil {
			readErr = err
			break
		}
	}
	if errors.Is(readErr, io.EOF) {
		return true, nil
	}
	return false, fmt.Errorf("%s 传输中断（已下载 %d MB）: %w", source.name, len(*data)>>20, readErr)
}

// fetchRegistryToken 按镜像源返回的 WWW-Authenticate Bearer 挑战换取拉取令牌，
// Docker Hub 与各公共镜像源的授权地址不同，靠挑战头自动发现。
func fetchRegistryToken(ctx context.Context, client *http.Client, challenge string) (string, error) {
	scheme, rest, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("镜像源要求未知的授权方式 %q", challenge)
	}
	params := make(map[string]string)
	for _, part := range strings.Split(rest, ",") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		params[strings.ToLower(strings.TrimSpace(key))] = strings.Trim(strings.TrimSpace(value), `"`)
	}
	realm := params["realm"]
	if realm == "" {
		return "", errors.New("镜像源的授权挑战缺少 realm 地址")
	}
	query := url.Values{}
	for _, key := range []string{"service", "scope"} {
		if value := params[key]; value != "" {
			query.Set(key, value)
		}
	}
	if encoded := query.Encode(); encoded != "" {
		separator := "?"
		if strings.Contains(realm, "?") {
			separator = "&"
		}
		realm += separator + encoded
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, realm, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("获取镜像下载授权: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("获取镜像下载授权返回 HTTP %d", response.StatusCode)
	}
	var grant struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&grant); err != nil {
		return "", errors.New("镜像源未返回有效的下载授权")
	}
	if grant.Token != "" {
		return grant.Token, nil
	}
	if grant.AccessToken != "" {
		return grant.AccessToken, nil
	}
	return "", errors.New("镜像源未返回有效的下载授权")
}

func addQoderFiles(layer *tar.Writer, bundle []byte) error {
	source, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return err
	}
	defer source.Close()
	files := tar.NewReader(source)
	found := false
	for {
		header, err := files.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(header.Name, "./")
		mode := int64(0644)
		switch name {
		case "qoderclicn":
			name, mode = "usr/local/bin/qodercn", 0755
			found = true
		case "LICENSE", "NOTICE", "THIRD-PARTY-LICENSES", "PDF-THIRD-PARTY-NOTICES.txt":
			name = "usr/share/doc/qodercn/" + name
		default:
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return fmt.Errorf("无效的 QoderCN CLI 归档条目 %s", name)
		}
		if err := layer.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: header.Size}); err != nil {
			return err
		}
		if _, err := io.Copy(layer, files); err != nil {
			return err
		}
	}
	if !found {
		return errors.New("QoderCN CLI 归档缺少可执行文件")
	}
	return nil
}
