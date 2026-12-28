package wailsui

import (
	"testing"

	"copywhere/internal/input"
)

func TestSpeechOverlayPlacementUsesDisplayScale(t *testing.T) {
	cases := []struct {
		name    string
		monitor input.Rect
		wantX   int
		wantY   int
		wantLen int
	}{
		{
			name:    "100% 主屏",
			monitor: input.Rect{X: 0, Y: 0, W: 1920, H: 1080, Primary: true, Scale: 1},
			wantX:   1920 - 196,
			wantY:   1080 - 196,
			wantLen: 96,
		},
		{
			name:    "200% 主屏",
			monitor: input.Rect{X: 0, Y: 0, W: 2880, H: 1800, Primary: true, Scale: 2},
			wantX:   2880 - 392,
			wantY:   1800 - 392,
			wantLen: 192,
		},
		{
			name:    "125% 副屏（负坐标）",
			monitor: input.Rect{X: -1920, Y: -200, W: 1920, H: 1080, Scale: 1.25},
			wantX:   -1920 + 1920 - 245,
			wantY:   -200 + 1080 - 245,
			wantLen: 120,
		},
		{
			name:    "未知缩放按 100% 处理",
			monitor: input.Rect{X: 0, Y: 0, W: 1366, H: 768, Scale: 0},
			wantX:   1366 - 196,
			wantY:   768 - 196,
			wantLen: 96,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := placeSpeechOverlay(tc.monitor)
			if got.X != tc.wantX || got.Y != tc.wantY || got.Size != tc.wantLen {
				t.Fatalf("位置 = (%d,%d) 尺寸 %d，期望 (%d,%d) 尺寸 %d",
					got.X, got.Y, got.Size, tc.wantX, tc.wantY, tc.wantLen)
			}
		})
	}
}

func TestSpeechOverlayKeepsLogicalOffsetFromBottomRight(t *testing.T) {
	const scale = 2.0
	monitor := input.Rect{X: 0, Y: 0, W: 2880, H: 1800, Scale: scale}
	got := placeSpeechOverlay(monitor)

	rightGap := float64(monitor.X+monitor.W-(got.X+got.Size)) / scale
	bottomGap := float64(monitor.Y+monitor.H-(got.Y+got.Size)) / scale
	if rightGap != 100 || bottomGap != 100 {
		t.Fatalf("距右边 %.2f DIP、距底边 %.2f DIP，期望各 100 DIP", rightGap, bottomGap)
	}
}
