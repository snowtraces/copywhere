package wailsui

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"copywhere/internal/store"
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
	if dir == "" {
		return ReceiveDataView{}, errors.New("接收目录未配置")
	}
	if inDir(s.favoriteDir(), dir) {
		return ReceiveDataView{Directory: dir}, nil
	}
	var excluded []string
	for _, path := range []string{s.favoriteDir(), s.favPath} {
		if relative, ok := dataRelativePath(dir, path); ok {
			excluded = append(excluded, filepath.ToSlash(relative))
		}
	}
	return listDataFiles(dir, excluded...)
}

func (s *Service) FavoriteData() (ReceiveDataView, error) {
	s.favMu.Lock()
	defer s.favMu.Unlock()
	return listDataFiles(s.favoriteDir())
}

func listDataFiles(dir string, excluded ...string) (ReceiveDataView, error) {
	view := ReceiveDataView{Directory: dir, Files: []ReceiveDataFile{}}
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
		if slices.Contains(excluded, path) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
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
		path := filepath.Join(dir, filepath.FromSlash(file.Path))
		if rel, ok := dataRelativePath(s.favPath, path); inDir(s.favoriteDir(), path) || ok && rel == "." {
			failures = append(failures, fmt.Errorf("%s: 请在收藏区管理此文件", file.Path))
			continue
		}
		if err := removeReceiveFile(root, file); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", file.Path, err))
		} else {
			removed++
		}
	}
	return removed, errors.Join(failures...)
}

func inDir(dir, path string) bool {
	_, ok := dataRelativePath(dir, path)
	return ok
}

func dataRelativePath(dir, path string) (string, bool) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absDir, absPath)
	return rel, err == nil && filepath.IsLocal(rel)
}

func (s *Service) CleanFavoriteData(dir string, files []ReceiveDataFile) (int, error) {
	s.favMu.Lock()
	defer s.favMu.Unlock()
	db := s.store()
	if db == nil {
		return 0, errors.New("消息库不可用，无法清理收藏")
	}
	if dir != s.favoriteDir() {
		return 0, errors.New("收藏目录已更改，请刷新后重试")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	abs, err := filepath.Abs(dir)
	if err != nil {
		return 0, err
	}
	trash, err := os.MkdirTemp(dir, ".pending-delete-")
	if err != nil {
		return 0, err
	}
	defer os.Remove(trash)
	moved := make(map[string]string)
	var failures []error
	for _, file := range files {
		path, err := checkedDataPath(root, file)
		staged := filepath.Join(filepath.Base(trash), fmt.Sprint(len(moved)))
		if err == nil {
			err = root.Rename(path, staged)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", file.Path, err))
			continue
		}
		moved[path] = staged
	}
	if len(moved) == 0 {
		return 0, errors.Join(failures...)
	}
	// 副本先改名暂存，再清掉对应的收藏状态；清库失败就把文件改回去（不丢数据）。
	cleared, err := s.clearFavoritesForCopies(db, abs, moved)
	if err != nil {
		failures = append(failures, err)
		for path, staged := range moved {
			failures = append(failures, root.Rename(staged, path))
		}
		return 0, errors.Join(failures...)
	}
	removed := 0
	for path, staged := range moved {
		if err := root.Remove(staged); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
			continue
		}
		removed++
		_ = root.Remove(filepath.Dir(path))
	}
	for _, id := range cleared {
		s.syncWindowFavorite(id, false, "")
	}
	return removed, errors.Join(failures...)
}

// clearFavoritesForCopies 把收藏副本已在 moved 里的记录标记为未收藏，返回受影响的记录 ID。
func (s *Service) clearFavoritesForCopies(db *store.Store, favoriteDir string, moved map[string]string) ([]string, error) {
	list, err := db.Favorites()
	if err != nil {
		return nil, err
	}
	var cleared []string
	for _, message := range list {
		record := storeToView(message)
		if record.FavoritePath == "" {
			continue
		}
		relative, err := filepath.Rel(favoriteDir, record.FavoritePath)
		if err != nil || moved[relative] == "" {
			continue
		}
		if err := db.ClearFavorite(record.ID); err != nil {
			return cleared, err
		}
		cleared = append(cleared, record.ID)
	}
	return cleared, nil
}

func removeReceiveFile(root *os.Root, file ReceiveDataFile) error {
	path, err := checkedDataPath(root, file)
	if err != nil {
		return err
	}
	return root.Remove(path)
}

func checkedDataPath(root *os.Root, file ReceiveDataFile) (string, error) {
	path, err := filepath.Localize(file.Path)
	if err != nil || path == "." {
		return "", errors.New("无效的文件路径")
	}
	for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errors.New("不允许通过链接清理文件")
		}
	}
	info, err := root.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != file.Size || !info.ModTime().Equal(file.ModifiedAt) {
		return "", errors.New("文件已变化，请刷新后重试")
	}
	return path, nil
}
