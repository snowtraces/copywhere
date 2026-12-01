package wailsui

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"

	"copywhere/internal/panel"
)

func (s *Service) favoriteDir() string {
	return filepath.Join(filepath.Dir(s.favPath), "favorite-files")
}

func (s *Service) migrateFavoriteFilesLocked() {
	next := slices.Clone(s.favs)
	var copied []panel.FileView
	for i, record := range next {
		if record.Text || record.FavoritePath != "" {
			continue
		}
		path, err := s.copyFavoriteFile(record)
		if err != nil {
			continue
		}
		next[i].FavoritePath = path
		copied = append(copied, next[i])
	}
	if len(copied) == 0 {
		return
	}
	if err := s.saveFavoritesLocked(next); err != nil {
		log.Printf("迁移收藏文件失败: %v", err)
		for _, r := range copied {
			s.removeFavoriteCopy(r)
		}
	}
}

// SetFavorite 保存一条收藏。文件先写入独立副本，保存成功后界面才标为收藏。
func (s *Service) SetFavorite(record panel.FileView, selected bool) (panel.FileView, error) {
	s.favMu.Lock()
	defer s.favMu.Unlock()
	panel.EnsureRecordID(&record)
	index := slices.IndexFunc(s.favs, func(r panel.FileView) bool { return r.ID == record.ID })
	next := slices.Clone(s.favs)
	if !selected {
		if index >= 0 {
			previous := s.favs[index]
			next = slices.Delete(next, index, index+1)
			if err := s.saveFavoritesLocked(next); err != nil {
				return record, err
			}
			s.removeFavoriteCopy(previous)
		}
		record.Fav, record.FavoritePath = false, ""
		return record, nil
	}

	if index >= 0 {
		return s.favs[index], nil
	}
	record.Fav, record.FavoritePath = true, ""
	if !record.Text {
		path, err := s.copyFavoriteFile(record)
		if err != nil {
			return record, fmt.Errorf("复制收藏文件失败: %w", err)
		}
		record.FavoritePath = path
	}
	if err := s.saveFavoritesLocked(append(next, record)); err != nil {
		s.removeFavoriteCopy(record)
		return record, err
	}
	return record, nil
}

func (s *Service) copyFavoriteFile(record panel.FileView) (string, error) {
	source := record.Path
	if source == "" && filepath.IsAbs(record.Detail) {
		source = record.Detail
	}
	if !filepath.IsAbs(source) {
		return "", errors.New("找不到这条消息的本地文件")
	}
	info, err := os.Stat(source)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("仅支持收藏普通文件")
	}
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()

	dir := s.favoriteDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	subdir := fmt.Sprintf("%x", sha256.Sum256([]byte(record.ID)))
	if err := root.Mkdir(subdir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	path := filepath.Join(subdir, filepath.Base(source))
	out, err := os.CreateTemp(dir, ".copying-")
	if err != nil {
		return "", err
	}
	tmp := filepath.Base(out.Name())
	defer root.Remove(tmp)
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return "", err
	}
	latest, err := in.Stat()
	if err != nil {
		return "", err
	}
	if latest.Size() != info.Size() || !latest.ModTime().Equal(info.ModTime()) {
		return "", errors.New("原文件在复制期间发生变化，请重试")
	}
	if err := root.Rename(tmp, path); err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(dir, path))
}

func (s *Service) removeFavoriteCopy(record panel.FileView) {
	if record.FavoritePath == "" {
		return
	}
	dir := s.favoriteDir()
	abs, err := filepath.Abs(dir)
	if err != nil {
		return
	}
	relative, err := filepath.Rel(abs, record.FavoritePath)
	if err != nil || !filepath.IsLocal(relative) {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	if err := root.Remove(relative); err == nil {
		_ = root.Remove(filepath.Dir(relative))
	}
}
