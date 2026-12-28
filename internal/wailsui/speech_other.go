//go:build !windows

package wailsui

import "fmt"

func (s *Service) PrepareSpeechAssets() error {
	return fmt.Errorf("语音输入当前仅支持 Windows")
}

func (s *Service) RecognizeSpeech(string) (string, error) {
	return "", fmt.Errorf("语音输入当前仅支持 Windows")
}

func speechAssetsStatus() SpeechAssetStatus { return SpeechAssetStatus{} }
