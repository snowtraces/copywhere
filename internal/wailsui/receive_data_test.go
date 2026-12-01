package wailsui

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeReceiveDataFile(t *testing.T, parent, name, content string) string {
	t.Helper()
	path := filepath.Join(parent, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReceiveDataListsAndCleansSelectedFiles(t *testing.T) {
	svc, _, cfg := newTestService(t)
	keep := writeReceiveDataFile(t, cfg.ReceiveDir, "keep.txt", "keep")
	remove := writeReceiveDataFile(t, cfg.ReceiveDir, "截图/photo.png", "photo")
	older := time.Now().Add(-time.Hour)
	if err := os.Chtimes(keep, older, older); err != nil {
		t.Fatal(err)
	}
	view, err := svc.ReceiveData()
	if err != nil || view.Directory != cfg.ReceiveDir || len(view.Files) != 2 || view.TotalBytes != 9 {
		t.Fatalf("ReceiveData = %+v, %v", view, err)
	}
	if view.Files[0].Path != "截图/photo.png" || view.Files[1].Path != "keep.txt" {
		t.Fatalf("文件路径或排序错误: %+v", view.Files)
	}
	if count, err := svc.CleanReceiveData(view.Directory, view.Files[:1]); err != nil || count != 1 {
		t.Fatalf("CleanReceiveData = %d, %v", count, err)
	}
	if _, err := os.Stat(remove); !os.IsNotExist(err) {
		t.Fatalf("选中文件未删除: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(remove)); err != nil {
		t.Fatalf("不应删除子目录: %v", err)
	}
	refreshed, err := svc.ReceiveData()
	if err != nil || len(refreshed.Files) != 1 || refreshed.Files[0].Path != "keep.txt" || refreshed.TotalBytes != 4 {
		t.Fatalf("清理后清单错误: %+v, %v", refreshed, err)
	}
}

func TestCleanReceiveDataRejectsUnsafeOrStaleSelection(t *testing.T) {
	svc, _, cfg := newTestService(t)
	outside := writeReceiveDataFile(t, filepath.Dir(cfg.ReceiveDir), "outside.txt", "keep")
	outsideInfo, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	path := writeReceiveDataFile(t, cfg.ReceiveDir, "changed.txt", "old")
	view, err := svc.ReceiveData()
	if err != nil || len(view.Files) != 1 {
		t.Fatalf("ReceiveData = %+v, %v", view, err)
	}
	if count, err := svc.CleanReceiveData(filepath.Dir(cfg.ReceiveDir), view.Files); err == nil || count != 0 {
		t.Fatalf("不应接受其他接收目录: %d, %v", count, err)
	}
	if err := os.WriteFile(path, []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := append(view.Files, ReceiveDataFile{Path: "../outside.txt", Size: outsideInfo.Size(), ModifiedAt: outsideInfo.ModTime()})
	if count, err := svc.CleanReceiveData(view.Directory, files); err == nil || count != 0 {
		t.Fatalf("不应删除已变化或目录外的文件: %d, %v", count, err)
	}
	for _, protected := range []string{path, outside} {
		if _, err := os.Stat(protected); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReceiveDataSkipsDirectorySymlink(t *testing.T) {
	svc, _, cfg := newTestService(t)
	outsideDir := t.TempDir()
	outside := writeReceiveDataFile(t, outsideDir, "outside.txt", "keep")
	if err := os.Symlink(outsideDir, filepath.Join(cfg.ReceiveDir, "link")); err != nil {
		t.Skipf("无法创建目录符号链接: %v", err)
	}
	view, err := svc.ReceiveData()
	if err != nil || len(view.Files) != 0 || view.TotalBytes != 0 {
		t.Fatalf("不应扫描目录链接: %+v, %v", view, err)
	}
	info, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	file := ReceiveDataFile{Path: "link/outside.txt", Size: info.Size(), ModifiedAt: info.ModTime()}
	if count, err := svc.CleanReceiveData(view.Directory, []ReceiveDataFile{file}); err == nil || count != 0 {
		t.Fatalf("不应通过目录链接删除文件: %d, %v", count, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}
