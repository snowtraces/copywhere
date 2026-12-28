package wailsui

import (
	"math"

	"copywhere/internal/input"
)

const (
	// speechOverlaySize 是语音提示圆形窗口的逻辑直径（DIP）。
	speechOverlaySize = 96
	// speechOverlayEdgeOffset 是圆形窗口距所在显示器右边、下边的逻辑距离。
	speechOverlayEdgeOffset = 100
)

// speechOverlayPlacement 是换算到物理像素后的悬浮窗几何信息。
type speechOverlayPlacement struct {
	X    int
	Y    int
	Size int
}

// placeSpeechOverlay 在光标所在显示器上，把圆形语音提示放到右下角，
// 并让窗口右边、下边分别距屏幕边缘 100 DIP。显示器的物理尺寸与缩放比
// 一起参与计算，避免高分屏下窗口被裁成半圆或贴出屏幕。
func placeSpeechOverlay(monitor input.Rect) speechOverlayPlacement {
	scale := monitor.Scale
	if scale <= 0 {
		scale = 1
	}
	size := int(math.Round(float64(speechOverlaySize) * scale))
	inset := int(math.Round(float64(speechOverlaySize+speechOverlayEdgeOffset) * scale))
	return speechOverlayPlacement{
		X:    monitor.X + monitor.W - inset,
		Y:    monitor.Y + monitor.H - inset,
		Size: size,
	}
}
