package wailsui

// 收藏区：收藏一条文件消息时，把文件复制一份到 ~/.copywhere/favorite-files/<id 哈希>/<文件名>，
// 这样即使原文件被移走/删除，收藏的内容还在；「数据 → 收藏区」就是按文件管理这些副本。
//
// 消息与收藏状态存在 SQLite（store），这里只负责副本文件的复制/删除与 favorite_path 的回写。

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"copywhere/internal/panel"
)

func (s *Service) favoriteDir() string {
	return filepath.Join(filepath.Dir(s.favPath), "favorite-files")
}

// migrateFavoriteFilesLocked 给「已收藏但还没有副本」的历史记录补一份副本。
// 调用方必须持有 favMu。
func (s *Service) migrateFavoriteFilesLocked() {
	db := s.store()
	if db == nil {
		return
	}
	list, err := db.Favorites()
	if err != nil {
		return
	}
	for _, message := range list {
		record := storeToView(message)
		if record.Text || record.FavoritePath != "" {
			continue
		}
		path, err := s.copyFavoriteFile(record)
		if err != nil {
			continue // 原文件不在了：保留收藏记录，不生成副本
		}
		if err := db.UpdateFavoritePath(record.ID, path); err != nil {
			log.Printf("补收藏副本失败: %v", err)
			continue
		}
		s.syncWindowFavorite(record.ID, true, path)
	}
}

// SetFavorite 收藏 / 取消收藏一条消息。selected=true 为收藏（文件消息先复制副本，
// 复制成功才写库），selected=false 为取消（先写库再删副本）。
func (s *Service) SetFavorite(record panel.FileView, selected bool) (panel.FileView, error) {
	db := s.store()
	if db == nil {
		return record, errors.New("消息库不可用，无法收藏")
	}
	s.favMu.Lock()
	defer s.favMu.Unlock()
	panel.EnsureRecordID(&record)

	// 收藏可能针对一条还没入库的历史记录（旧 localStorage/旧 JSON 迁移），先补齐记录。
	if _, err := db.Insert(viewToStore(record)); err != nil {
		return record, err
	}

	existing, err := db.Favorites()
	if err != nil {
		return record, err
	}
	var current *panel.FileView
	for _, m := range existing {
		if m.ID == record.ID {
			view := storeToView(m)
			current = &view
			break
		}
	}

	if !selected {
		if current == nil {
			record.Fav, record.FavoritePath = false, ""
			return record, nil
		}
		if err := db.ClearFavorite(record.ID); err != nil {
			return record, err
		}
		s.removeFavoriteCopy(*current)
		s.syncWindowFavorite(record.ID, false, "")
		cancelled := *current
		cancelled.Fav, cancelled.FavoritePath = false, ""
		return cancelled, nil
	}

	// 已收藏：直接返回库里那份（带 favoritePath），不重复复制文件。
	if current != nil {
		return *current, nil
	}

	record.Fav, record.FavoritePath = true, ""
	if !record.Text {
		path, err := s.copyFavoriteFile(record)
		if err != nil {
			return record, fmt.Errorf("复制收藏文件失败: %w", err)
		}
		record.FavoritePath = path
	}
	if err := db.SetFavorite(record.ID, record.FavoritePath); err != nil {
		s.removeFavoriteCopy(record)
		return record, err
	}
	s.syncWindowFavorite(record.ID, true, record.FavoritePath)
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
	// 复制期间原文件被改动：放弃这次副本，避免收藏到半截内容。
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

// syncWindowFavorite 把收藏状态同步到内存里的时间线窗口，避免下次重绘时星标回退。
func (s *Service) syncWindowFavorite(id string, fav bool, favoritePath string) {
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	for i := range s.feed {
		if s.feed[i].ID == id {
			s.feed[i].Fav = fav
			s.feed[i].FavoritePath = favoritePath
		}
	}
}
