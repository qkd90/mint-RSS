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
	"net/http"
	"strings"
	"time"
)

const (
	// 与 Dockerfile 中固定的 Debian 镜像和 QoderCN CLI 版本对应。
	debianLayerHash = "40748add9f4f6f944f334cbfc286590d6e93f60fb06f6ee7ffa1b894080ad861"
	debianDiffID    = "sha256:54ae9782e24f4abba5eebc5cc388f983b590abb011b69f20e0e592240bb7a698"
	qoderURL        = "https://static.qoder.com.cn/qoder-cli-cn/releases/1.1.109/qoderclicn-linux-x64.tar.gz"
	qoderHash       = "95ccbc0268d54307cd4c1c5f2ab67da8f8819d61010a87814c814d69079e56cc"
)

func downloadRuntime(ctx context.Context) (base, qoder []byte, err error) {
	client := &http.Client{Timeout: 4 * time.Minute}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/debian:pull", nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("请求 Docker Hub 的公开镜像下载授权: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("请求 Docker Hub 的公开镜像下载授权返回 HTTP %d", response.StatusCode)
	}
	var grant struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&grant); err != nil || grant.Token == "" {
		return nil, nil, errors.New("Docker Hub 未返回有效的公开镜像下载授权")
	}

	fmt.Println("下载 Debian 运行时")
	base, err = downloadRuntimeAsset(ctx, client, "https://registry-1.docker.io/v2/library/debian/blobs/sha256:"+debianLayerHash, debianLayerHash, grant.Token, 48<<20)
	if err != nil {
		return nil, nil, fmt.Errorf("下载 Debian 运行时: %w", err)
	}
	fmt.Println("下载 QoderCN CLI")
	qoder, err = downloadRuntimeAsset(ctx, client, qoderURL, qoderHash, "", 128<<20)
	if err != nil {
		return nil, nil, fmt.Errorf("下载 QoderCN CLI: %w", err)
	}
	return base, qoder, nil
}

func downloadRuntimeAsset(ctx context.Context, client *http.Client, url, hash, bearer string, maxSize int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("服务器返回 HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || int64(len(data)) > maxSize || fmt.Sprintf("%x", sha256.Sum256(data)) != hash {
		return nil, errors.New("下载文件大小或 SHA-256 不符")
	}
	return data, nil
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
