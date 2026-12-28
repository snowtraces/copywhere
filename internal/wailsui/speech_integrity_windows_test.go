//go:build windows

package wailsui

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSpeechFileMatchesSHA256(t *testing.T) {
	dir := t.TempDir()
	content := []byte(strings.Repeat("valid-speech-asset-", 24))
	path := filepath.Join(dir, "asset.bin")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	want := testSHA256(content)

	if !speechFileMatches(path, want, int64(len(content))) {
		t.Fatal("大小和摘要都一致的文件应判定有效")
	}
	if speechFileMatches(path, want, int64(len(content)+1)) {
		t.Fatal("小于最小大小的文件应判定无效")
	}
	if speechFileMatches(path, strings.Repeat("0", 64), int64(len(content))) {
		t.Fatal("摘要不一致的文件必须判定无效")
	}
	if speechFileMatches(filepath.Join(dir, "missing.bin"), want, 0) {
		t.Fatal("不存在的文件应判定无效")
	}

	corrupt := append([]byte(nil), content...)
	corrupt[len(corrupt)/2] ^= 0xff
	corruptPath := filepath.Join(dir, "corrupt.bin")
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if speechFileMatches(corruptPath, want, int64(len(corrupt))) {
		t.Fatal("大小相同但内容损坏的文件必须被摘要校验拒绝")
	}

	// 已缓存为有效的文件被同大小改写后，必须重新计算摘要而不是沿用旧缓存。
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if speechFileMatches(path, want, int64(len(content))) {
		t.Fatal("文件内容变化后不能沿用旧的摘要缓存")
	}
}

func TestDownloadSpeechFileVerifiesSHA256BeforePublishing(t *testing.T) {
	good := []byte(strings.Repeat("good-asset-payload-", 32))
	want := testSHA256(good)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("evil-asset-payload-", 32)))
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "asset.bin")
	if err := os.WriteFile(path, []byte("previous-good-copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Service{}
	err := downloadSpeechFile(s, path, server.URL, "测试资源", 1, want)
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("错误内容应被 SHA-256 校验拒绝，实际: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "previous-good-copy" {
		t.Fatalf("校验失败不能覆盖已有文件，实际内容: %q", got)
	}
	if _, err := os.Stat(path + ".download"); !os.IsNotExist(err) {
		t.Fatalf("校验失败后不应残留下载临时文件: %v", err)
	}

	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(good)
	})
	if err := downloadSpeechFile(s, path, server.URL, "测试资源", 1, want); err != nil {
		t.Fatalf("摘要正确时下载应成功: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(good) {
		t.Fatalf("校验通过后应原子替换为新文件，实际长度 %d", len(got))
	}
}

func TestSenseVoiceAssetsUsePinnedRevisionAndDigest(t *testing.T) {
	for name, rawURL := range map[string]string{
		"模型": senseVoiceModelURL,
		"词表": senseVoiceTokensURL,
	} {
		if strings.Contains(rawURL, "Revision=master") {
			t.Errorf("%s 下载地址不能跟随可变 master 分支: %s", name, rawURL)
		}
		if !strings.Contains(rawURL, "Revision=86e8419945232992ca39d11fe98ede736531b977") {
			t.Errorf("%s 下载地址未固定到已核验的修订: %s", name, rawURL)
		}
	}
	for name, digest := range map[string]string{
		"模型": senseVoiceModelSHA256,
		"词表": senseVoiceTokensSHA256,
	} {
		if len(digest) != 64 {
			t.Errorf("%s 的 SHA-256 长度 = %d，期望 64", name, len(digest))
		}
		if _, err := hex.DecodeString(digest); err != nil {
			t.Errorf("%s 的 SHA-256 不是合法十六进制: %v", name, err)
		}
	}
}
