package wailsui

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"copywhere/internal/config"
)

func TestSpeechRuntimeSnapshotReadsWithoutConfigMutex(t *testing.T) {
	s, _, _ := newTestService(t)
	s.mu.Lock()
	s.cfg.SpeechInput = true
	s.cfg.SpeechHotkey = "shift"
	s.syncSpeechRuntimeLocked()
	s.mu.Unlock()

	type snapshot struct {
		enabled bool
		hotkey  string
	}
	result := make(chan snapshot, 1)
	go func() {
		result <- snapshot{enabled: s.SpeechInputEnabled(), hotkey: s.SpeechHotkey()}
	}()

	// 低级键盘/鼠标钩子线程只允许读原子快照；即使业务线程正持有配置锁也必须立即返回。
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case got := <-result:
		if !got.enabled || got.hotkey != "shift" {
			t.Fatalf("原子快照 = %+v，期望 enabled=true hotkey=shift", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("读取语音开关/快捷键时被配置锁阻塞")
	}
}

func TestSaveSettingsRefreshesSpeechRuntimeSnapshot(t *testing.T) {
	s, _, _ := newTestService(t)
	if got := s.SpeechHotkey(); got != "ctrl" {
		t.Fatalf("默认快捷键 = %q，期望 ctrl", got)
	}
	if err := s.SaveSettings(map[string]any{"speech_hotkey": "ctrl_space"}); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	if got := s.SpeechHotkey(); got != "ctrl_space" {
		t.Fatalf("保存后的快捷键 = %q，期望 ctrl_space", got)
	}
}

func TestSpeechPreprocessSettingDefaultsOnAndCanBeToggled(t *testing.T) {
	s, _, cfg := newTestService(t)
	if !s.Settings().SpeechPreprocess || !cfg.SpeechPreprocessOn() {
		t.Fatal("语音音频预处理默认应开启")
	}

	if err := s.SaveSettings(map[string]any{"speech_preprocess": false}); err != nil {
		t.Fatalf("关闭音频预处理: %v", err)
	}
	if s.Settings().SpeechPreprocess || cfg.SpeechPreprocessOn() {
		t.Fatal("保存 speech_preprocess=false 后设置页与运行时配置都应关闭")
	}
	data, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatalf("读取落盘配置: %v", err)
	}
	var onDisk config.Config
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatalf("解析落盘配置: %v", err)
	}
	if onDisk.SpeechPreprocessOn() {
		t.Fatal("关闭音频预处理应落盘到 config.json")
	}

	if err := s.SaveSettings(map[string]any{"speech_preprocess": true}); err != nil {
		t.Fatalf("重新开启音频预处理: %v", err)
	}
	if !s.Settings().SpeechPreprocess || !cfg.SpeechPreprocessOn() {
		t.Fatal("再次保存开启后应恢复音频预处理")
	}
}

func TestSpeechSpatialSettingDefaultsOffAndCanBeToggled(t *testing.T) {
	s, _, cfg := newTestService(t)
	if s.Settings().SpeechSpatial || cfg.SpeechSpatialOn() {
		t.Fatal("双麦空间近场默认应关闭")
	}
	if err := s.SaveSettings(map[string]any{"speech_spatial": true}); err != nil {
		t.Fatalf("开启双麦空间近场: %v", err)
	}
	if !s.Settings().SpeechSpatial || !cfg.SpeechSpatialOn() {
		t.Fatal("保存 speech_spatial=true 后设置页与运行时配置都应开启")
	}
	data, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatalf("读取落盘配置: %v", err)
	}
	var onDisk config.Config
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatalf("解析落盘配置: %v", err)
	}
	if !onDisk.SpeechSpatialOn() {
		t.Fatal("开启双麦空间近场应落盘到 config.json")
	}
	if err := s.SaveSettings(map[string]any{"speech_spatial": false}); err != nil {
		t.Fatalf("关闭双麦空间近场: %v", err)
	}
	if s.Settings().SpeechSpatial || cfg.SpeechSpatialOn() {
		t.Fatal("保存 speech_spatial=false 后应关闭双麦空间近场")
	}
}

func TestSaveSettingsSchedulesSpeechAssetsWithoutBlocking(t *testing.T) {
	t.Setenv("AppData", t.TempDir())
	s, _, _ := newTestService(t)
	origPrepare := prepareSpeechAssetsFn
	var releaseOnce sync.Once
	release := make(chan struct{})
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	started := make(chan struct{})
	finished := make(chan struct{})
	var startOnce sync.Once
	prepareSpeechAssetsFn = func(*Service) error {
		startOnce.Do(func() { close(started) })
		<-release
		close(finished)
		return errors.New("模拟下载失败")
	}
	t.Cleanup(func() {
		prepareSpeechAssetsFn = origPrepare
		closeRelease()
	})

	events := make(chan map[string]any, 64)
	s.setEmitter(func(name string, data any) {
		if name == "cw:speech-assets" {
			payload, _ := data.(map[string]any)
			events <- payload
		}
	})

	result := make(chan error, 1)
	go func() {
		result <- s.SaveSettings(map[string]any{"speech_input": true})
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("资源准备失败不应让已落盘的设置返回错误: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveSettings 被语音资源下载阻塞")
	}
	if !s.SpeechInputEnabled() {
		t.Fatal("设置保存后原子开关应立即为开启")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("开启语音后未启动后台资源准备")
	}

	closeRelease()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("后台资源准备未结束")
	}
	select {
	case payload := <-events:
		if got, _ := payload["error"].(string); got == "" {
			t.Fatalf("资源准备失败应随状态事件上报警告，实际: %v", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("后台资源准备结束后未通知前端刷新资源状态")
	}
}

func TestSaveSettingsRetriesSpeechAssetsAfterFailure(t *testing.T) {
	t.Setenv("AppData", t.TempDir())
	s, _, _ := newTestService(t)
	origPrepare := prepareSpeechAssetsFn
	attempts := make(chan int, 4)
	prepared := make(chan struct{}, 4)
	var calls int
	prepareSpeechAssetsFn = func(*Service) error {
		calls++
		attempts <- calls
		prepared <- struct{}{}
		if calls == 1 {
			return errors.New("模拟首次下载失败")
		}
		return nil
	}
	t.Cleanup(func() { prepareSpeechAssetsFn = origPrepare })

	events := make(chan map[string]any, 8)
	s.setEmitter(func(name string, data any) {
		if name == "cw:speech-assets" {
			payload, _ := data.(map[string]any)
			events <- payload
		}
	})

	if err := s.SaveSettings(map[string]any{"speech_input": true}); err != nil {
		t.Fatalf("首次开启语音: %v", err)
	}
	select {
	case got := <-attempts:
		if got != 1 {
			t.Fatalf("首次资源准备序号 = %d", got)
		}
	case <-time.After(time.Second):
		t.Fatal("首次开启后未启动资源准备")
	}
	select {
	case <-prepared:
	case <-time.After(time.Second):
		t.Fatal("首次资源准备未结束")
	}
	select {
	case payload := <-events:
		if payload["error"] == nil {
			t.Fatalf("首次失败应携带错误状态: %v", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("首次失败后未发送状态事件")
	}

	// 前端不会重复发送未变的 speech_input；用户改其他设置再保存也必须能重试。
	if err := s.SaveSettings(map[string]any{"node_name": "RETRY-AFTER-FAIL"}); err != nil {
		t.Fatalf("失败后再次保存: %v", err)
	}
	select {
	case got := <-attempts:
		if got != 2 {
			t.Fatalf("重试序号 = %d，期望 2", got)
		}
	case <-time.After(time.Second):
		t.Fatal("首次资源准备失败后，再次保存设置没有重试资源准备")
	}
	select {
	case <-prepared:
	case <-time.After(time.Second):
		t.Fatal("重试的资源准备未结束")
	}
	select {
	case payload := <-events:
		if payload["error"] != nil {
			t.Fatalf("重试成功不应携带错误: %v", payload)
		}
	case <-time.After(time.Second):
		t.Fatal("重试成功后未发送状态事件")
	}
}
