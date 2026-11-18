package wailsui

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type ReceiveDataFile struct {
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modifiedAt"`
}

type ReceiveDataView struct {
	Directory  string            `json:"directory"`
	TotalBytes int64             `json:"totalBytes"`
	Files      []ReceiveDataFile `json:"files"`
}

func (s *Service) ReceiveData() (ReceiveDataView, error) {
	s.mu.Lock()
	dir := s.cfg.ReceiveDir
	s.mu.Unlock()
	view := ReceiveDataView{Directory: dir, Files: []ReceiveDataFile{}}
	if dir == "" {
		return view, errors.New("接收目录未配置")
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return view, nil
	}
	if err != nil {
		return view, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			view.Files = append(view.Files, ReceiveDataFile{Path: path, Size: info.Size(), ModifiedAt: info.ModTime()})
			view.TotalBytes += info.Size()
		}
		return nil
	})
	sort.SliceStable(view.Files, func(first, second int) bool {
		return view.Files[first].ModifiedAt.After(view.Files[second].ModifiedAt)
	})
	return view, err
}

func (s *Service) CleanReceiveData(dir string, files []ReceiveDataFile) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dir == "" || s.cfg.ReceiveDir != dir {
		return 0, errors.New("接收目录已更改，请刷新后重试")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	removed := 0
	var failures []error
	for _, file := range files {
		if err := removeReceiveFile(root, file); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", file.Path, err))
		} else {
			removed++
		}
	}
	return removed, errors.Join(failures...)
}

func removeReceiveFile(root *os.Root, file ReceiveDataFile) error {
	path, err := filepath.Localize(file.Path)
	if err != nil || path == "." {
		return errors.New("无效的文件路径")
	}
	for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("不允许通过链接清理文件")
		}
	}
	info, err := root.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != file.Size || !info.ModTime().Equal(file.ModifiedAt) {
		return errors.New("文件已变化，请刷新后重试")
	}
	return root.Remove(path)
}
