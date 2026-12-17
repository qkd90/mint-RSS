package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	imageName       = "mint-rss"
	version         = "v2.4"
	imageTag        = imageName + ":" + version
	imageArch       = "amd64"
	imageArchive    = imageName + "-" + version + ".tar"
	oldAMD64Archive = "mint-rss-amd64.tar"
	oldARM64Archive = "mint-rss-arm64.tar"
	caURL           = "https://curl.se/ca/cacert.pem"
	caPath          = "etc/ssl/certs/ca-certificates.crt"
	caMaxSize       = 2 << 20
)

func main() {
	arch := flag.String("arch", imageArch, "目标架构（amd64）")
	flag.Parse()
	if *arch != "" && *arch != imageArch {
		fmt.Fprintln(os.Stderr, "构造镜像仅支持 amd64")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := packageImage(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "打包失败", err)
		os.Exit(1)
	}
}

func packageImage(ctx context.Context) error {
	if _, err := os.Stat("Dockerfile"); err != nil {
		return fmt.Errorf("请从 Mint RSS 项目目录运行: %w", err)
	}
	dist, err := filepath.Abs("dist")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dist, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dist, ".package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	fmt.Println("下载 Mozilla 公共 CA 证书")
	certificates, err := downloadCA(ctx)
	if err != nil {
		return err
	}
	base, qoder, err := downloadRuntime(ctx)
	if err != nil {
		return err
	}
	executable := filepath.Join(stage, "mint-rss")
	goCommand := "go"
	buildEnv := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+imageArch)
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		// IDE 可能指定独立的 Go SDK，子进程应使用该 SDK 的 go 和编译器。
		goCommand = filepath.Join(goroot, "bin", "go")
		if runtime.GOOS == "windows" {
			goCommand += ".exe"
		}
		buildEnv = append(buildEnv, "GOTOOLCHAIN=local")
	}
	fmt.Printf("构建 linux/%s\n", imageArch)
	// 版本和构建时间写入二进制，部署后可在页面侧栏和 /healthz 核对；时间用 ISO 形式避免空格引号问题。
	ldflags := fmt.Sprintf("-s -w -X main.buildVersion=%s -X main.buildTime=%s", version, time.Now().Format("2006-01-02T15:04"))
	build := exec.CommandContext(ctx, goCommand, "build", "-trimpath", "-ldflags="+ldflags, "-o", executable, ".")
	build.Env = buildEnv
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("构建 linux/%s: %w", imageArch, err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	stagedArchive := filepath.Join(stage, imageArchive)
	hash, err := writeImage(stagedArchive, binary, certificates, base, qoder)
	if err != nil {
		return fmt.Errorf("生成 %s: %w", imageArchive, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 同版本归档在完整生成后替换，其他版本可用于回退。
	output := filepath.Join(dist, imageArchive)
	if err := os.Rename(stagedArchive, output); err != nil {
		return fmt.Errorf("发布镜像: %w", err)
	}
	fmt.Println(output)
	fmt.Printf("SHA-256 %s\n", hash)
	if err := cleanOldImages(dist); err != nil {
		return fmt.Errorf("新镜像已生成，清理旧包失败: %w", err)
	}
	return nil
}

func cleanOldImages(dist string) error {
	root, err := os.OpenRoot(dist)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}

	const oldDirectoryTime = "20060102-150405.000"
	var obsolete []string
	for _, entry := range entries {
		name := entry.Name()
		if (name == oldAMD64Archive || name == oldARM64Archive) && entry.Type().IsRegular() {
			obsolete = append(obsolete, name)
			continue
		}
		stamp, ok := strings.CutPrefix(name, "mint-rss-")
		if !ok || entry.Type() != fs.ModeDir {
			continue
		}
		if parsed, err := time.Parse(oldDirectoryTime, stamp); err != nil || parsed.Format(oldDirectoryTime) != stamp {
			continue
		}
		files, err := fs.ReadDir(root.FS(), name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		before := len(obsolete)
		for _, file := range files {
			if !file.Type().IsRegular() {
				continue
			}
			switch file.Name() {
			case oldAMD64Archive, oldARM64Archive, "SHA256SUMS.txt":
				obsolete = append(obsolete, filepath.Join(name, file.Name()))
			}
		}
		if len(obsolete)-before == len(files) {
			obsolete = append(obsolete, name)
		}
	}

	// 只移除已识别的文件，旧目录仅在清空后删除。
	var removeErr error
	for _, name := range obsolete {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeErr = errors.Join(removeErr, err)
		}
	}
	return removeErr
}

func downloadCA(ctx context.Context) ([]byte, error) {
	client := newDownloadClient()
	var lastErr error
	for attempt := 1; attempt <= downloadAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, time.Minute)
		certificates, err := fetchCertificates(attemptCtx, client)
		cancel()
		if err == nil {
			return certificates, nil
		}
		lastErr = err
		if attempt < downloadAttempts {
			fmt.Printf("重试 Mozilla 公共 CA 证书（%d/%d）\n", attempt+1, downloadAttempts)
		}
	}
	return nil, fmt.Errorf("下载公共 CA 证书: %w", lastErr)
}

func fetchCertificates(ctx context.Context, client *http.Client) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, caURL, nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载公共 CA 证书返回 HTTP %d", response.StatusCode)
	}
	certificates, err := io.ReadAll(io.LimitReader(response.Body, caMaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(certificates) > caMaxSize || !x509.NewCertPool().AppendCertsFromPEM(certificates) {
		return nil, errors.New("下载的公共 CA 证书文件无效")
	}
	return certificates, nil
}

func writeImage(path string, binary, certificates, base, qoder []byte) (string, error) {
	var layer bytes.Buffer
	diff := sha256.New()
	compressed := gzip.NewWriter(&layer)
	fs := tar.NewWriter(io.MultiWriter(diff, compressed))
	for _, dir := range []tar.Header{
		{Name: "data/", Typeflag: tar.TypeDir, Mode: 0755, Uid: 65532, Gid: 65532},
		{Name: "tmp/", Typeflag: tar.TypeDir, Mode: 01777},
		{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "etc/ssl/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "etc/ssl/certs/", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "usr/share/doc/qodercn/", Typeflag: tar.TypeDir, Mode: 0755},
	} {
		if err := fs.WriteHeader(&dir); err != nil {
			return "", err
		}
	}
	err := errors.Join(
		addFile(fs, "mint-rss", 0755, binary),
		addFile(fs, caPath, 0644, certificates),
		addQoderFiles(fs, qoder),
		fs.Close(), compressed.Close(),
	)
	if err != nil {
		return "", err
	}

	config, err := json.Marshal(map[string]any{
		"architecture": imageArch,
		"os":           "linux",
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{debianDiffID, fmt.Sprintf("sha256:%x", diff.Sum(nil))}},
		"config": map[string]any{
			"User":         "65532:65532",
			"Env":          []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/data", "MINT_LISTEN=:8080", "MINT_DB=/data/mint-rss.db"},
			"Labels":       map[string]string{"org.opencontainers.image.version": version},
			"Entrypoint":   []string{"/mint-rss"},
			"ExposedPorts": map[string]struct{}{"8080/tcp": {}},
			"Volumes":      map[string]struct{}{"/data": {}},
			"Healthcheck": map[string]any{
				"Test":        []string{"CMD", "/mint-rss", "healthcheck"},
				"Interval":    30 * time.Second,
				"Timeout":     5 * time.Second,
				"StartPeriod": 5 * time.Second,
			},
		},
	})
	if err != nil {
		return "", err
	}
	configPath := fmt.Sprintf("%x.json", sha256.Sum256(config))
	basePath := debianLayerHash + ".tar.gz"
	layerPath := fmt.Sprintf("%x.tar.gz", sha256.Sum256(layer.Bytes()))
	manifest, err := json.Marshal([]map[string]any{{
		"Config": configPath, "RepoTags": []string{imageTag}, "Layers": []string{basePath, layerPath},
	}})
	if err != nil {
		return "", err
	}

	file, err := os.Create(path)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	archive := tar.NewWriter(io.MultiWriter(file, sum))
	err = errors.Join(
		addFile(archive, configPath, 0644, config),
		addFile(archive, basePath, 0644, base),
		addFile(archive, layerPath, 0644, layer.Bytes()),
		addFile(archive, "manifest.json", 0644, manifest),
		archive.Close(), file.Close(),
	)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func addFile(writer *tar.Writer, name string, mode int64, data []byte) error {
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := writer.Write(data)
	return err
}
