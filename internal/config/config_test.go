package config

import "testing"

func TestSpeechPreprocessDefaultsOnForNewAndOldConfig(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SpeechPreprocessOn() {
		t.Fatal("新配置默认应开启语音音频预处理")
	}
	// 旧版 config.json 没有 speech_preprocess 字段，升级后也应保持开启。
	legacy := &Config{}
	if !legacy.SpeechPreprocessOn() {
		t.Fatal("旧配置缺少 speech_preprocess 字段时应默认开启")
	}

	off := false
	cfg.SpeechPreprocess = &off
	if cfg.SpeechPreprocessOn() {
		t.Fatal("显式关闭 speech_preprocess 后应关闭预处理")
	}
}

func TestSpeechSpatialDefaultsOffForNewAndOldConfig(t *testing.T) {
	cfg, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SpeechSpatialOn() {
		t.Fatal("双麦空间近场为实验项，新配置默认应关闭")
	}
	var legacy Config
	if legacy.SpeechSpatialOn() {
		t.Fatal("旧配置缺少 speech_spatial 字段时应默认关闭")
	}
	on := true
	cfg.SpeechSpatial = &on
	if !cfg.SpeechSpatialOn() {
		t.Fatal("显式开启 speech_spatial 后应启用双麦空间近场")
	}
}
