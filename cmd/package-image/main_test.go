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
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestVersionedImage(t *testing.T) {
	compose, err := os.ReadFile(filepath.Join("..", "..", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	content := strings.ReplaceAll(string(compose), "\r\n", "\n")
	if !strings.Contains(content, "\n    image: "+imageTag+"\n") ||
		!strings.Contains(content, "\n    container_name: "+strings.TrimSuffix(imageArchive, ".tar")+"\n") {
		t.Fatalf("compose.yaml 的镜像和容器版本应使用 %s", version)
	}

	var qoder bytes.Buffer
	zip := gzip.NewWriter(&qoder)
	assets := tar.NewWriter(zip)
	if err := errors.Join(addFile(assets, "./qoderclicn", 0755, []byte("test CLI")), assets.Close(), zip.Close()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), imageArchive)
	if _, err := writeImage(path, []byte("test executable"), []byte("test certificates"), []byte("test base"), qoder.Bytes()); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	files := make(map[string][]byte)
	reader := tar.NewReader(archive)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = data
	}
	var manifest []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil || len(manifest) != 1 ||
		len(manifest[0].RepoTags) != 1 || manifest[0].RepoTags[0] != imageTag {
		t.Fatalf("归档的镜像标签应为 %s，实际 %+v，%v", imageTag, manifest, err)
	}
	var config struct {
		Config struct {
			Labels map[string]string
			Env    []string
		}
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(files[manifest[0].Config], &config); err != nil ||
		config.Config.Labels["org.opencontainers.image.version"] != version {
		t.Fatalf("镜像元数据的版本应为 %s，实际 %v，%v", version, config.Config.Labels, err)
	}
	layers := manifest[0].Layers
	if len(layers) != 2 || len(config.RootFS.DiffIDs) != 2 || config.RootFS.DiffIDs[0] != debianDiffID ||
		string(files[layers[0]]) != "test base" || !slices.Contains(config.Config.Env, "HOME=/data") {
		t.Fatal("镜像应包含 Debian 运行时，且 HOME 指向持久化数据卷")
	}
	runtime, err := gzip.NewReader(bytes.NewReader(files[layers[1]]))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	layer := tar.NewReader(runtime)
	for {
		header, err := layer.Next()
		if err != nil {
			t.Fatalf("应用层缺少 QoderCN CLI: %v", err)
		}
		if header.Name == "usr/local/bin/qodercn" {
			if header.Mode != 0755 {
				t.Fatalf("CLI 应可执行，实际权限 %o", header.Mode)
			}
			break
		}
	}
}

func TestDownloadProxyFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"代理提前断开", 0},
		{"代理明确拒绝", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var connections atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				connections.Add(1)
				if tc.status == 0 {
					panic(http.ErrAbortHandler) // 在 CONNECT 返回响应前断开。
				}
				w.WriteHeader(tc.status)
			}))
			defer proxy.Close()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 0 {
					t.Error("代理明确拒绝时不应直连")
				}
				if r.Header.Get("Range") != "bytes=3-" {
					t.Error("直连重试应保留续传位置")
				}
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "def")
			}))
			defer server.Close()

			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := newDownloadClient()
			transport := client.Transport.(*downloadTransport)
			transport.Proxy = http.ProxyURL(proxyURL)
			transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			data := []byte("abc")
			received, err := fetchInto(t.Context(), client, downloadSource{name: "test", url: server.URL}, nil, &data, 1<<20)
			if connections.Load() != 1 {
				t.Fatalf("应先尝试一次代理，实际 %d 次", connections.Load())
			}
			if tc.status == 0 && (err != nil || !received || string(data) != "abcdef") {
				t.Fatalf("代理中断后应直连续传，实际 %q，%v", data, err)
			}
			if tc.status != 0 && (err == nil || received || string(data) != "abc") {
				t.Fatalf("代理拒绝时应保留错误和原有进度，实际 %q，%v", data, err)
			}
		})
	}
}

func TestDownloadAssetResumes(t *testing.T) {
	content := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		start := 0
		if value := r.Header.Get("Range"); strings.HasPrefix(value, "bytes=") {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(value, "bytes="), "-"))
		}
		if start > len(content) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)-start))
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
			w.WriteHeader(http.StatusPartialContent)
		}
		if requests == 1 {
			// 第一次只发送一部分数据后断开连接，模拟传输中断。
			w.Write(content[start : start+10])
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Write(content[start:])
	}))
	defer server.Close()

	client := newDownloadClient()
	data, err := downloadAsset(context.Background(), client,
		[]downloadSource{{name: "test", url: server.URL}}, hash, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("续传后应恢复完整内容，实际 %q", data)
	}
	if requests < 2 {
		t.Fatalf("传输中断后应断点续传重试，实际请求 %d 次", requests)
	}
}

func TestDownloadAssetRegistryAuth(t *testing.T) {
	content := []byte("base image bytes")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.URL.Query().Get("service") != "test-registry" || r.URL.Query().Get("scope") != "repository:library/debian:pull" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"access_token":"granted"}`)
		case "/blob":
			if r.Header.Get("Authorization") != "Bearer granted" {
				w.Header().Set("Www-Authenticate",
					fmt.Sprintf(`Bearer realm=%q,service="test-registry",scope="repository:library/debian:pull"`, server.URL+"/token"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write(content)
		}
	}))
	defer server.Close()

	client := newDownloadClient()
	data, err := downloadAsset(context.Background(), client,
		[]downloadSource{{name: "test", url: server.URL + "/blob"}}, hash, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("授权后应返回完整内容，实际 %q", data)
	}
}

func TestCleanOldImages(t *testing.T) {
	dist := t.TempDir()
	oldRelease := "mint-rss-20261202-175415.650"
	oldReleaseWithNotes := "mint-rss-20261202-205829.752"
	removed := []string{
		oldAMD64Archive,
		oldARM64Archive,
		filepath.Join(oldRelease, oldAMD64Archive),
		filepath.Join(oldRelease, oldARM64Archive),
		filepath.Join(oldRelease, "SHA256SUMS.txt"),
		filepath.Join(oldReleaseWithNotes, oldAMD64Archive),
	}
	kept := []string{
		imageArchive,
		"mint-rss-v0.9.tar",
		"SHA256SUMS.txt",
		filepath.Join(oldReleaseWithNotes, "notes.txt"),
		filepath.Join("mint-rss-backup", oldAMD64Archive),
		filepath.Join(".package-active", imageArchive),
	}
	for _, name := range append(removed, kept...) {
		path := filepath.Join(dist, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := cleanOldImages(dist); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range append(removed, oldRelease) {
		if _, err := os.Lstat(filepath.Join(dist, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("应清理 %s，实际得到 %v", name, err)
		}
	}
	for _, name := range kept {
		contents, err := os.ReadFile(filepath.Join(dist, name))
		if err != nil || string(contents) != name {
			t.Errorf("应保留 %s，实际得到 %q，%v", name, contents, err)
		}
	}
}
