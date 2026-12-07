package main

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

	path := filepath.Join(t.TempDir(), imageArchive)
	if _, err := writeImage(path, []byte("test executable"), []byte("test certificates")); err != nil {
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
		if strings.HasSuffix(header.Name, ".json") {
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			files[header.Name] = data
		}
	}
	var manifest []struct {
		Config   string
		RepoTags []string
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil || len(manifest) != 1 ||
		len(manifest[0].RepoTags) != 1 || manifest[0].RepoTags[0] != imageTag {
		t.Fatalf("归档的镜像标签应为 %s，实际 %+v，%v", imageTag, manifest, err)
	}
	var config struct {
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(files[manifest[0].Config], &config); err != nil ||
		config.Config.Labels["org.opencontainers.image.version"] != version {
		t.Fatalf("镜像元数据的版本应为 %s，实际 %v，%v", version, config.Config.Labels, err)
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
